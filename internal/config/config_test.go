// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// fakeHostname is the host name source of the tests.
func fakeHostname() (string, error) { return "pve01.example.com", nil }

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func errorLines(errs []error) []string {
	lines := make([]string, len(errs))
	for i, err := range errs {
		lines[i] = err.Error()
	}
	return lines
}

func parseFixture(t *testing.T, name string, scope Scope) *Config {
	t.Helper()
	cfg, errs := Parse(readFixture(t, name), scope, fakeHostname)
	if len(errs) > 0 {
		t.Fatalf("Parse(%s): unexpected errors:\n%s", name, strings.Join(errorLines(errs), "\n"))
	}
	if cfg == nil {
		t.Fatalf("Parse(%s): nil config and no errors", name)
	}
	return cfg
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		file  string
		scope Scope
		want  []string
	}{
		// Sections for each scope.
		{"empty.yaml", ScopeValidate, []string{"the file must have an esxi section, a proxmox section, or both"}},
		{"empty.yaml", ScopeESXi, []string{"esxi: section is required"}},
		{"empty.yaml", ScopeProxmox, []string{"proxmox: section is required"}},
		{"comment_only.yaml", ScopeValidate, []string{"the file must have an esxi section, a proxmox section, or both"}},
		{"list_root.yaml", ScopeValidate, []string{"line 1: the file must be a YAML mapping, not a list"}},
		{"multi_doc.yaml", ScopeProxmox, []string{"line 4: the file must have only one YAML document"}},

		// YAML syntax.
		{"syntax.yaml", ScopeESXi, []string{"line 4: invalid YAML: mapping values are not allowed in this context"}},
		{"syntax_tab.yaml", ScopeESXi, []string{"line 2: invalid YAML: found character that cannot start any token"}},
		// The yaml parser gives the line of the key with the wrong indent.
		{"syntax_indent.yaml", ScopeESXi, []string{"line 4: invalid YAML: did not find expected key"}},

		// Unknown keys at several depths, duplicate keys, merge keys.
		{"unknown_keys.yaml", ScopeESXi, []string{
			"line 4: sensor_roles[0].sensortype: unknown key; the known keys are match, sensor_type, role",
			"line 7: esxi.listen.adress: unknown key; the known keys are address, tls_cert_file, tls_key_file, client_ca_file, username, password_file",
			"line 17: esxi.insecure: unknown key; the known keys are listen, hosts, username, password_file, ca_file, interval, timeout, concurrency, login_backoff",
			"line 23: proxmox.push.gzip: unknown key; the known keys are url, username, password_file, ca_file, timeout, max_buffer_age",
			"line 26: proxmox.ipmi.sdr_cache: unknown key; the known keys are interval, timeout",
			"line 27: log_level: unknown key; the known keys are sensor_roles, esxi, proxmox",
		}},
		{"duplicate_key.yaml", ScopeESXi, []string{"line 13: esxi.interval: key is already set at line 12"}},
		{"anchors.yaml", ScopeESXi, []string{"line 13: esxi.<<: merge keys are not supported"}},

		// Type errors: in every scope.
		{"types.yaml", ScopeValidate, []string{
			"line 1: sensor_roles: must be a list, not a mapping",
			`line 5: esxi.listen.address: "9272" must be host:port or :port`,
			"line 6: esxi.listen.tls_cert_file: must be a string, not a list",
			"line 10: esxi.hosts: must be a list, not a mapping",
			"line 15: esxi.interval: must be a duration with a unit, for example 30s, not an integer",
			"line 16: esxi.timeout: must be a duration with a unit, for example 30s, not a boolean",
			"line 17: esxi.concurrency: must be an integer, not a string",
			`line 18: esxi.login_backoff: "15 minutes" is not a valid duration; use a number with a unit, for example 30s`,
			"line 20: proxmox.interval: must be a duration with a unit, for example 30s, not a number",
			"line 21: proxmox.push: must be a mapping, not a string",
			"line 22: proxmox.ipmi: must be a mapping, not a string",
			"line 23: proxmox.storage: must be a mapping, not a list",
		}},
		// The esxi value error on line 5 is not checked in the proxmox scope.
		{"types.yaml", ScopeProxmox, []string{
			"line 1: sensor_roles: must be a list, not a mapping",
			"line 6: esxi.listen.tls_cert_file: must be a string, not a list",
			"line 10: esxi.hosts: must be a list, not a mapping",
			"line 15: esxi.interval: must be a duration with a unit, for example 30s, not an integer",
			"line 16: esxi.timeout: must be a duration with a unit, for example 30s, not a boolean",
			"line 17: esxi.concurrency: must be an integer, not a string",
			`line 18: esxi.login_backoff: "15 minutes" is not a valid duration; use a number with a unit, for example 30s`,
			"line 20: proxmox.interval: must be a duration with a unit, for example 30s, not a number",
			"line 21: proxmox.push: must be a mapping, not a string",
			"line 22: proxmox.ipmi: must be a mapping, not a string",
			"line 23: proxmox.storage: must be a mapping, not a list",
		}},
		{"types_integer.yaml", ScopeESXi, []string{"line 12: esxi.concurrency: must be an integer, not a number"}},

		// Null values and null sections.
		{"null_section.yaml", ScopeProxmox, []string{
			`line 6: proxmox.ipmi: has no value; write "ipmi: {}" to use the default values, or remove the key`,
			`line 7: proxmox.storage: has no value; write "storage: {}" to use the default values, or remove the key`,
		}},
		{"null_section.yaml", ScopeESXi, []string{"esxi: section is required"}},
		{"null_esxi.yaml", ScopeValidate, []string{"line 1: esxi: has no value"}},
		{"null_values.yaml", ScopeESXi, []string{
			"line 1: sensor_roles: has no value; set a list or remove the key",
			"line 3: esxi.listen: has no value",
			"line 4: esxi.hosts: has no value; set a list or remove the key",
			"line 5: esxi.username: has no value; set a value or remove the key",
			"line 8: esxi.timeout: has no value; set a value or remove the key",
		}},

		// esxi values.
		{"esxi_required.yaml", ScopeESXi, []string{
			"line 1: esxi.hosts: value is required",
			"line 1: esxi.username: value is required",
			"line 1: esxi.password_file: value is required",
			"line 1: esxi.ca_file: value is required",
			"line 2: esxi.listen.username: value is required",
			"line 2: esxi.listen.password_file: value is required",
		}},
		// TLS on /metrics: both files or neither. A client CA needs TLS.
		{"esxi_tls_cert_only.yaml", ScopeESXi, []string{
			"line 2: esxi.listen.tls_key_file: value is required when esxi.listen.tls_cert_file is set",
		}},
		{"esxi_tls_key_only.yaml", ScopeESXi, []string{
			"line 2: esxi.listen.tls_cert_file: value is required when esxi.listen.tls_key_file is set",
		}},
		{"esxi_plain_client_ca.yaml", ScopeValidate, []string{
			"line 3: esxi.listen.client_ca_file: is allowed only with esxi.listen.tls_cert_file and esxi.listen.tls_key_file",
		}},
		// The TLS pair is a value check: not checked in the proxmox scope.
		{"esxi_tls_key_only.yaml", ScopeProxmox, []string{"proxmox: section is required"}},
		{"esxi_no_listen.yaml", ScopeESXi, []string{
			"line 1: esxi.listen: section is required",
			"line 2: esxi.hosts: must have at least one host",
			"line 3: esxi.username: must not be empty",
		}},
		{"esxi_values.yaml", ScopeValidate, []string{
			`line 3: esxi.listen.address: "localhost" must be host:port or :port`,
			`line 4: esxi.listen.tls_cert_file: "exporter-tls-cert" must be an absolute path`,
			`line 5: esxi.listen.tls_key_file: "./exporter-tls-key" must be an absolute path`,
			"line 6: esxi.listen.client_ca_file: ${CREDENTIALS_DIRECTORY} is allowed only at the start of the path",
			`line 7: esxi.listen.username: must not contain ":"`,
			"line 8: esxi.listen.password_file: must name a file after ${CREDENTIALS_DIRECTORY}/",
			`line 12: esxi.password_file: "$CREDENTIALS_DIRECTORY/esxi-password" must be an absolute path`,
			"line 13: esxi.ca_file: must not be empty",
			"line 14: esxi.interval: must be at least 20s",
			"line 15: esxi.timeout: must be less than esxi.interval (10s)",
			"line 16: esxi.concurrency: must be from 1 to 64",
			"line 17: esxi.login_backoff: must be at least 1m",
		}},
		{"esxi_timeout.yaml", ScopeESXi, []string{
			"line 14: esxi.timeout: must be less than esxi.interval (20s)",
			"line 15: esxi.concurrency: must be from 1 to 64",
		}},
		{"esxi_zero_timeout.yaml", ScopeESXi, []string{
			`line 3: esxi.listen.address: port "0" must be a number from 1 to 65535`,
			"line 13: esxi.timeout: must be more than 0s",
		}},
		{"esxi_hosts.yaml", ScopeESXi, []string{
			`line 18: esxi.hosts[7]: "https://esxi08.example.com" must be host or host:port, without a scheme`,
			`line 19: esxi.hosts[8]: "esxi09.example.com/sdk" must be host or host:port, without a path`,
			`line 20: esxi.hosts[9]: "root@esxi10.example.com" must be host or host:port, without a user name`,
			`line 21: esxi.hosts[10]: port "0" must be a number from 1 to 65535`,
			`line 22: esxi.hosts[11]: port "https" must be a number from 1 to 65535`,
			`line 23: esxi.hosts[12]: "[esxi13.example.com]:443": only an IPv6 address can be in brackets`,
			`line 24: esxi.hosts[13]: "esxi 14.example.com" is not a valid host name or IP address`,
			"line 25: esxi.hosts[14]: must not be empty",
			`line 26: esxi.hosts[15]: "esxi01.example.com" is already in the list at esxi.hosts[0]`,
			"line 27: esxi.hosts[16]: has no value; set a value or remove the key",
			`line 28: esxi.hosts[17]: port "" must be a number from 1 to 65535`,
		}},
		// Value errors in the esxi section are not checked in the proxmox scope.
		{"esxi_hosts.yaml", ScopeProxmox, []string{"proxmox: section is required"}},

		// proxmox values.
		{"proxmox_required.yaml", ScopeValidate, []string{"line 1: proxmox.push: section is required"}},
		{"proxmox_push_empty.yaml", ScopeProxmox, []string{
			"line 2: proxmox.push.url: value is required",
			"line 2: proxmox.push.password_file: value is required",
			"line 2: proxmox.push.ca_file: value is required",
		}},
		{"proxmox_values.yaml", ScopeProxmox, []string{
			"line 2: proxmox.node: must not be empty",
			"line 3: proxmox.interval: must be at least 10s",
			"line 5: proxmox.push.url: must use https, not http",
			`line 6: proxmox.push.username: must not contain ":"`,
			`line 7: proxmox.push.password_file: "push-password" must be an absolute path`,
			"line 9: proxmox.push.timeout: must be more than 0s",
			"line 10: proxmox.push.max_buffer_age: must be from 0s to 1h",
			"line 12: proxmox.ipmi.interval: must be at least 30s",
			"line 13: proxmox.ipmi.timeout: must be less than proxmox.ipmi.interval (10s)",
			"line 15: proxmox.storage.interval: must be at least 1m",
			"line 16: proxmox.storage.timeout: must be more than 0s",
			`line 17: proxmox.storage.ssacli_path: "ssacli" must be an absolute path`,
			"line 18: proxmox.storage.storcli_path: ${CREDENTIALS_DIRECTORY} is expanded only in *_file keys; use an absolute path",
		}},
		{"proxmox_timeouts.yaml", ScopeProxmox, []string{
			"line 5: proxmox.push.url: must not have a fragment (#)",
			"line 8: proxmox.push.timeout: must be less than proxmox.interval (10s)",
			"line 9: proxmox.push.max_buffer_age: must be from 0s to 1h",
			"line 12: proxmox.ipmi.timeout: must be less than proxmox.ipmi.interval (30s)",
			"line 15: proxmox.storage.timeout: must be less than proxmox.storage.interval (1m)",
		}},
		{"push_userinfo.yaml", ScopeProxmox, []string{
			"line 3: proxmox.push.url: must not contain a user name or a password; use proxmox.push.username and proxmox.push.password_file",
		}},

		// sensor_roles: the errors of sensor.Compile with the line of the key.
		{"sensor_roles.yaml", ScopeESXi, []string{
			// The regexp text comes from the sensor package.
			"line 2: sensor_roles[0].match: error parsing regexp: missing closing ): *",
			`line 5: sensor_roles[1].sensor_type: "temperatures" is not one of temperature, fan, voltage, current, power, other`,
			`line 6: sensor_roles[1].role: "CPU" must use only lowercase letters, digits and _`,
			"line 7: sensor_roles[2].match: value is required",
			"line 7: sensor_roles[2].role: value is required",
			"line 8: sensor_roles[3].role: value is required",
			"line 9: sensor_roles[4]: must be a mapping, not a string",
			"line 10: sensor_roles[5]: has no value",
		}},

		// Scope: value errors only in the sections of the scope; type errors
		// in all sections.
		{"scope.yaml", ScopeESXi, nil},
		{"scope.yaml", ScopeValidate, []string{
			"line 13: proxmox.push: section is required",
			"line 14: proxmox.interval: must be at least 10s",
			`line 15: proxmox.ipmi: has no value; write "ipmi: {}" to use the default values, or remove the key`,
		}},
		{"scope.yaml", ScopeProxmox, []string{
			"line 13: proxmox.push: section is required",
			"line 14: proxmox.interval: must be at least 10s",
			`line 15: proxmox.ipmi: has no value; write "ipmi: {}" to use the default values, or remove the key`,
		}},
		{"scope_type.yaml", ScopeESXi, []string{
			"line 14: proxmox.interval: must be a duration with a unit, for example 30s, not an integer",
		}},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSuffix(tt.file, ".yaml")+"/"+scopeName(tt.scope), func(t *testing.T) {
			cfg, errs := Parse(readFixture(t, tt.file), tt.scope, fakeHostname)
			got := errorLines(errs)
			if !matchLines(got, tt.want) {
				t.Errorf("errors:\n got: %s\nwant: %s", strings.Join(got, "\n      "), strings.Join(tt.want, "\n      "))
			}
			if (cfg == nil) != (len(tt.want) > 0) {
				t.Errorf("config = %v with %d errors", cfg, len(got))
			}
			for _, line := range got {
				if strings.Contains(line, "s3cret") {
					t.Errorf("error shows the password: %s", line)
				}
			}
		})
	}
}

// matchLines compares error lines. A wanted line that ends with "*" is a
// prefix.
func matchLines(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i, w := range want {
		if p, ok := strings.CutSuffix(w, "*"); ok && strings.HasPrefix(got[i], p) {
			continue
		}
		if got[i] != w {
			return false
		}
	}
	return true
}

func scopeName(s Scope) string {
	switch s {
	case ScopeValidate:
		return "validate"
	case ScopeESXi:
		return "esxi"
	case ScopeProxmox:
		return "proxmox"
	}
	return "unknown"
}

func TestErrorsOnOneLine(t *testing.T) {
	data := []byte("\"a\\nb\": 1\nsensor_roles:\n  - match: \"x\\n(\"\n    role: r\n")
	_, errs := Parse(data, ScopeValidate, fakeHostname)
	want := []string{
		"the file must have an esxi section, a proxmox section, or both",
		`line 1: a\nb: unknown key; the known keys are sensor_roles, esxi, proxmox`,
		`line 3: sensor_roles[0].match: error parsing regexp: *`,
	}
	got := errorLines(errs)
	if !matchLines(got, want) {
		t.Errorf("errors:\n got: %q\nwant: %q", got, want)
	}
	for _, line := range got {
		if strings.ContainsAny(line, "\r\n") {
			t.Errorf("error with a newline: %q", line)
		}
	}
}

// sensor.Compile gets only the rules that decode. An error of a later rule
// still has the index and the line of that rule in the file.
func TestSensorRolesErrorAfterSkippedRules(t *testing.T) {
	data := []byte(`sensor_roles:
  - just a string
  - match: 'CPU'
    role: [cpu]
  - match: 'Fan.*'
    role: Fan
  - match: 'PSU('
    role: psu
` + esxiBase)
	_, errs := Parse(data, ScopeESXi, fakeHostname)
	want := []string{
		"line 2: sensor_roles[0]: must be a mapping, not a string",
		"line 4: sensor_roles[1].role: must be a string, not a list",
		`line 6: sensor_roles[2].role: "Fan" must use only lowercase letters, digits and _`,
		"line 7: sensor_roles[3].match: error parsing regexp: missing closing ): `PSU(`",
	}
	if got := errorLines(errs); !reflect.DeepEqual(got, want) {
		t.Errorf("errors:\n got: %q\nwant: %q", got, want)
	}
}

func TestUnknownScope(t *testing.T) {
	_, errs := Parse(readFixture(t, "esxi_minimal.yaml"), Scope(0), fakeHostname)
	if got := errorLines(errs); !reflect.DeepEqual(got, []string{"unknown configuration scope 0"}) {
		t.Errorf("errors = %q", got)
	}
}

func TestExamples(t *testing.T) {
	tests := []struct {
		file  string
		scope Scope
	}{
		{"esxi.yaml", ScopeESXi},
		{"esxi.yaml", ScopeValidate},
		{"proxmox.yaml", ScopeProxmox},
		{"proxmox.yaml", ScopeValidate},
	}
	for _, tt := range tests {
		t.Run(tt.file+"/"+scopeName(tt.scope), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "examples", tt.file))
			if err != nil {
				t.Fatal(err)
			}
			cfg, errs := Parse(data, tt.scope, fakeHostname)
			if len(errs) > 0 {
				t.Fatalf("errors:\n%s", strings.Join(errorLines(errs), "\n"))
			}
			if got := cfg.Roles.Role("Inlet Temp", sensor.Temperature); got != "inlet" {
				t.Errorf("role of Inlet Temp = %q, want inlet", got)
			}
			if got := cfg.Roles.Role("02-CPU 1", sensor.Temperature); got != "cpu" {
				t.Errorf("role of 02-CPU 1 = %q, want cpu", got)
			}
			if got := cfg.Roles.Role("Inlet Temp", sensor.Fan); got != "" {
				t.Errorf("role of fan Inlet Temp = %q, want none", got)
			}
			switch tt.file {
			case "esxi.yaml":
				if cfg.ESXi == nil || cfg.Proxmox != nil {
					t.Fatalf("ESXi = %v, Proxmox = %v", cfg.ESXi, cfg.Proxmox)
				}
				want := []string{"esxi01.example.com", "esxi02.example.com", "esxi03.example.com"}
				if !reflect.DeepEqual(cfg.ESXi.Hosts, want) {
					t.Errorf("hosts = %q", cfg.ESXi.Hosts)
				}
			case "proxmox.yaml":
				if cfg.ESXi != nil || cfg.Proxmox == nil {
					t.Fatalf("ESXi = %v, Proxmox = %v", cfg.ESXi, cfg.Proxmox)
				}
				if cfg.Proxmox.IPMI == nil || cfg.Proxmox.Storage == nil {
					t.Errorf("IPMI = %v, Storage = %v", cfg.Proxmox.IPMI, cfg.Proxmox.Storage)
				}
				if got := cfg.Proxmox.Push.PasswordFile; got != "${CREDENTIALS_DIRECTORY}/push-password" {
					t.Errorf("push.password_file = %q, want it not expanded", got)
				}
			}
		})
	}
}

func TestESXiDefaults(t *testing.T) {
	cfg := parseFixture(t, "esxi_minimal.yaml", ScopeESXi)
	want := &ESXi{ //nolint:gosec // G101: file paths, not credentials.
		Listen: Listen{ //nolint:gosec // G101: file paths, not credentials.
			Address:      ":9272",
			TLSCertFile:  "/run/secrets/exporter-tls-cert",
			TLSKeyFile:   "/run/secrets/exporter-tls-key",
			Username:     "vmagent",
			PasswordFile: "/run/secrets/exporter-password",
		},
		Hosts:        []string{"esxi01.example.com"},
		Username:     "svc-hv-exporter",
		PasswordFile: "/run/secrets/esxi-password",
		CAFile:       "/etc/hypervisor-exporter/esxi-ca.pem",
		Interval:     60 * time.Second,
		Timeout:      30 * time.Second,
		Concurrency:  8,
		LoginBackoff: 15 * time.Minute,
	}
	if !reflect.DeepEqual(cfg.ESXi, want) {
		t.Errorf("esxi:\n got %+v\nwant %+v", cfg.ESXi, want)
	}
	if cfg.Proxmox != nil || len(cfg.SensorRoles) != 0 || cfg.Roles == nil {
		t.Errorf("proxmox = %v, sensor_roles = %v, roles = %v", cfg.Proxmox, cfg.SensorRoles, cfg.Roles)
	}
}

func TestESXiListenWithoutTLS(t *testing.T) {
	cfg := parseFixture(t, "esxi_plain.yaml", ScopeESXi)
	want := Listen{ //nolint:gosec // G101: file paths, not credentials.
		Address:      ":9272",
		Username:     "vmagent",
		PasswordFile: "/run/secrets/exporter-password",
	}
	if cfg.ESXi.Listen != want {
		t.Errorf("listen:\n got %+v\nwant %+v", cfg.ESXi.Listen, want)
	}
}

func TestProxmoxDefaults(t *testing.T) {
	cfg := parseFixture(t, "proxmox_minimal.yaml", ScopeProxmox)
	want := &Proxmox{
		Node:     "pve01",
		Interval: 30 * time.Second,
		Push: Push{
			URL:          "https://monitoring.example.com:8427/api/v1/import/prometheus",
			Username:     "pve01",
			PasswordFile: "${CREDENTIALS_DIRECTORY}/push-password",
			CAFile:       "/etc/hypervisor-exporter/push-ca.pem",
			Timeout:      10 * time.Second,
			MaxBufferAge: 10 * time.Minute,
		},
	}
	if !reflect.DeepEqual(cfg.Proxmox, want) {
		t.Errorf("proxmox:\n got %+v\nwant %+v", cfg.Proxmox, want)
	}
	if cfg.ESXi != nil {
		t.Errorf("esxi = %v, want nil", cfg.ESXi)
	}
}

func TestProxmoxEmptySections(t *testing.T) {
	cfg := parseFixture(t, "proxmox_sections.yaml", ScopeProxmox)
	p := cfg.Proxmox
	if p.Node != "pve01" || p.Push.Username != "pve01-push" || p.Push.MaxBufferAge != 0 {
		t.Errorf("node = %q, push.username = %q, push.max_buffer_age = %v", p.Node, p.Push.Username, p.Push.MaxBufferAge)
	}
	if want := (&IPMI{Interval: 60 * time.Second, Timeout: 30 * time.Second}); !reflect.DeepEqual(p.IPMI, want) {
		t.Errorf("ipmi = %+v, want %+v", p.IPMI, want)
	}
	want := &Storage{
		Interval:    10 * time.Minute,
		Timeout:     120 * time.Second,
		SSACLIPath:  "/usr/sbin/ssacli",
		StorCLIPath: "/opt/MegaRAID/storcli/storcli64",
	}
	if !reflect.DeepEqual(p.Storage, want) {
		t.Errorf("storage = %+v, want %+v", p.Storage, want)
	}
}

// esxiBase is a correct esxi section without interval and timeout.
const esxiBase = `esxi:
  listen:
    tls_cert_file: /run/secrets/exporter-tls-cert
    tls_key_file: /run/secrets/exporter-tls-key
    username: vmagent
    password_file: /run/secrets/exporter-password
  hosts: [esxi01.example.com]
  username: svc-hv-exporter
  password_file: /run/secrets/esxi-password
  ca_file: /etc/hypervisor-exporter/esxi-ca.pem
`

// proxmoxBase is a correct proxmox section without intervals and timeouts.
const proxmoxBase = `proxmox:
  node: pve01
  push:
    url: https://monitoring.example.com/api/v1/import/prometheus
    password_file: /etc/hypervisor-exporter/push-password
    ca_file: /etc/hypervisor-exporter/push-ca.pem
`

// TestDefaultTimeouts checks the rule in docs/configuration.md ("Timeouts"):
// the default timeout is the smaller of the stated default and half of the
// interval.
func TestDefaultTimeouts(t *testing.T) {
	esxi := func(c *Config) time.Duration { return c.ESXi.Timeout }
	push := func(c *Config) time.Duration { return c.Proxmox.Push.Timeout }
	ipmi := func(c *Config) time.Duration { return c.Proxmox.IPMI.Timeout }
	storage := func(c *Config) time.Duration { return c.Proxmox.Storage.Timeout }
	tests := []struct {
		name    string
		yaml    string
		scope   Scope
		timeout func(*Config) time.Duration
		want    time.Duration
		err     string
	}{
		{"esxi/10s", esxiBase + "  interval: 10s\n", ScopeESXi, esxi, 0, "line 11: esxi.interval: must be at least 20s"},
		{"esxi/20s", esxiBase + "  interval: 20s\n", ScopeESXi, esxi, 10 * time.Second, ""},
		{"esxi/30s", esxiBase + "  interval: 30s\n", ScopeESXi, esxi, 15 * time.Second, ""},
		{"esxi/1m", esxiBase + "  interval: 1m\n", ScopeESXi, esxi, 30 * time.Second, ""},
		{"esxi/5m", esxiBase + "  interval: 5m\n", ScopeESXi, esxi, 30 * time.Second, ""},
		{"push/10s", proxmoxBase + "  interval: 10s\n", ScopeProxmox, push, 5 * time.Second, ""},
		{"push/20s", proxmoxBase + "  interval: 20s\n", ScopeProxmox, push, 10 * time.Second, ""},
		{"push/30s", proxmoxBase + "  interval: 30s\n", ScopeProxmox, push, 10 * time.Second, ""},
		{"push/1m", proxmoxBase + "  interval: 1m\n", ScopeProxmox, push, 10 * time.Second, ""},
		{"ipmi/10s", proxmoxBase + "  ipmi: {interval: 10s}\n", ScopeProxmox, ipmi, 0, "line 7: proxmox.ipmi.interval: must be at least 30s"},
		{"ipmi/20s", proxmoxBase + "  ipmi: {interval: 20s}\n", ScopeProxmox, ipmi, 0, "line 7: proxmox.ipmi.interval: must be at least 30s"},
		{"ipmi/30s", proxmoxBase + "  ipmi: {interval: 30s}\n", ScopeProxmox, ipmi, 15 * time.Second, ""},
		{"ipmi/1m", proxmoxBase + "  ipmi: {interval: 1m}\n", ScopeProxmox, ipmi, 30 * time.Second, ""},
		{"ipmi/5m", proxmoxBase + "  ipmi: {interval: 5m}\n", ScopeProxmox, ipmi, 30 * time.Second, ""},
		{"storage/30s", proxmoxBase + "  storage: {interval: 30s}\n", ScopeProxmox, storage, 0, "line 7: proxmox.storage.interval: must be at least 1m"},
		{"storage/1m", proxmoxBase + "  storage: {interval: 1m}\n", ScopeProxmox, storage, 30 * time.Second, ""},
		{"storage/2m", proxmoxBase + "  storage: {interval: 2m}\n", ScopeProxmox, storage, 60 * time.Second, ""},
		{"storage/10m", proxmoxBase + "  storage: {interval: 10m}\n", ScopeProxmox, storage, 120 * time.Second, ""},
		// An explicit timeout: more than 0 and less than the interval.
		{"esxi/explicit", esxiBase + "  interval: 20s\n  timeout: 19s\n", ScopeESXi, esxi, 19 * time.Second, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errs := Parse([]byte(tt.yaml), tt.scope, fakeHostname)
			got := strings.Join(errorLines(errs), "\n")
			if tt.err != "" {
				if got != tt.err {
					t.Errorf("errors = %q, want %q", got, tt.err)
				}
				return
			}
			if got != "" {
				t.Fatalf("errors:\n%s", got)
			}
			if v := tt.timeout(cfg); v != tt.want {
				t.Errorf("timeout = %v, want %v", v, tt.want)
			}
		})
	}
}

func TestPushTimeoutExplicit(t *testing.T) {
	yaml := strings.Replace(proxmoxBase, "  push:\n", "  interval: 10s\n  push:\n    timeout: 9s\n", 1)
	cfg, errs := Parse([]byte(yaml), ScopeProxmox, fakeHostname)
	if len(errs) > 0 {
		t.Fatal(errorLines(errs))
	}
	if cfg.Proxmox.Push.Timeout != 9*time.Second {
		t.Errorf("push.timeout = %v, want 9s", cfg.Proxmox.Push.Timeout)
	}
}

func TestNodeDefault(t *testing.T) {
	data := readFixture(t, "proxmox_minimal.yaml")
	tests := []struct {
		name     string
		hostname func() (string, error)
		want     string
		err      string
	}{
		{"short", func() (string, error) { return "pve02", nil }, "pve02", ""},
		{"fqdn", func() (string, error) { return "pve03.example.com", nil }, "pve03", ""},
		{"empty", func() (string, error) { return ".example.com", nil }, "", "line 2: proxmox.node: is not set, and the short host name is empty"},
		{"error", func() (string, error) { return "", errors.New("no uts") }, "", "line 2: proxmox.node: is not set, and the host name is not available: no uts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errs := Parse(data, ScopeProxmox, tt.hostname)
			got := strings.Join(errorLines(errs), "\n")
			if got != tt.err {
				t.Fatalf("errors = %q, want %q", got, tt.err)
			}
			if tt.err != "" {
				return
			}
			if cfg.Proxmox.Node != tt.want || cfg.Proxmox.Push.Username != tt.want {
				t.Errorf("node = %q, push.username = %q, want %q", cfg.Proxmox.Node, cfg.Proxmox.Push.Username, tt.want)
			}
		})
	}
}

// The host name is read only when the proxmox section is checked and
// proxmox.node is not set.
func TestNodeHostnameNotUsed(t *testing.T) {
	fail := func() (string, error) {
		t.Error("hostname called")
		return "", errors.New("not expected")
	}
	parseOK := func(name string, scope Scope) {
		t.Helper()
		if _, errs := Parse(readFixture(t, name), scope, fail); len(errs) > 0 {
			t.Errorf("%s: %q", name, errorLines(errs))
		}
	}
	parseOK("proxmox_sections.yaml", ScopeProxmox) // node is set
	parseOK("scope.yaml", ScopeESXi)               // proxmox is not checked
}

func TestValidateBothSections(t *testing.T) {
	cfg, errs := Parse([]byte(esxiBase+proxmoxBase), ScopeValidate, fakeHostname)
	if len(errs) > 0 {
		t.Fatal(errorLines(errs))
	}
	if cfg.ESXi == nil || cfg.Proxmox == nil {
		t.Errorf("esxi = %v, proxmox = %v, want both", cfg.ESXi, cfg.Proxmox)
	}
	cfg, errs = Parse([]byte(esxiBase+proxmoxBase), ScopeESXi, fakeHostname)
	if len(errs) > 0 {
		t.Fatal(errorLines(errs))
	}
	if cfg.ESXi == nil || cfg.Proxmox != nil {
		t.Errorf("esxi scope: esxi = %v, proxmox = %v", cfg.ESXi, cfg.Proxmox)
	}
}

func TestLoad(t *testing.T) {
	cfg, errs := Load(filepath.Join("testdata", "esxi_minimal.yaml"), ScopeESXi)
	if len(errs) > 0 || cfg.ESXi == nil {
		t.Fatalf("Load: %q", errorLines(errs))
	}
	_, errs = Load(filepath.Join("testdata", "missing.yaml"), ScopeESXi)
	if len(errs) != 1 || errs[0].Error() != "cannot read the file: no such file or directory" {
		t.Errorf("Load of a missing file: %q", errorLines(errs))
	}
	if len(errs) == 1 && !errors.Is(errs[0], fs.ErrNotExist) {
		t.Errorf("Load of a missing file: %v is not fs.ErrNotExist", errs[0])
	}
}

// Load refuses a file that is not a regular file, or is larger than 1 MiB.
// It does not wait for a writer of a FIFO.
func TestLoadFileChecks(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.yaml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// A valid file of exactly 1 MiB: esxi_minimal.yaml and a long comment.
	data := readFixture(t, "esxi_minimal.yaml")
	data = append(data, '#')
	data = append(data, strings.Repeat("x", maxConfigSize-len(data)-1)...)
	data = append(data, '\n')
	limit := filepath.Join(dir, "limit.yaml")
	if err := os.WriteFile(limit, data, 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.yaml")
	if err := os.WriteFile(large, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, want string
	}{
		{"directory", dir, "cannot read the file: it is not a regular file"},
		{"fifo", fifo, "cannot read the file: it is not a regular file"},
		{"larger than 1 MiB", large, "cannot read the file: it is larger than 1 MiB"},
		{"1 MiB", limit, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errs := Load(tt.path, ScopeESXi)
			got := strings.Join(errorLines(errs), "\n")
			if got != tt.want {
				t.Errorf("Load errors = %q, want %q", got, tt.want)
			}
			if tt.want == "" && (cfg == nil || cfg.ESXi == nil) {
				t.Errorf("Load = %v, want the esxi section", cfg)
			}
		})
	}
}
