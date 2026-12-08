// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
	"time"
)

func TestCheckHost(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"esxi01.example.com", ""},
		{"esxi01", ""},
		{"esxi_01.example.com", ""},
		{"esxi01.example.com:8443", ""},
		{"192.0.2.1", ""},
		{"192.0.2.1:443", ""},
		{"2001:db8::1", ""},
		{"[2001:db8::1]", ""},
		{"[2001:db8::1]:8443", ""},
		{"", "must not be empty"},
		{"https://esxi01.example.com", `"https://esxi01.example.com" must be host or host:port, without a scheme`},
		{"user@esxi01.example.com", `"user@esxi01.example.com" must be host or host:port, without a user name`},
		{"esxi01.example.com/sdk", `"esxi01.example.com/sdk" must be host or host:port, without a path`},
		{"esxi01.example.com?x", `"esxi01.example.com?x" must be host or host:port, without a path`},
		{"esxi01.example.com:65536", `port "65536" must be a number from 1 to 65535`},
		{"esxi01.example.com:", `port "" must be a number from 1 to 65535`},
		{":443", `"" is not a valid host name or IP address`},
		{"esxi01..example.com", `"esxi01..example.com" is not a valid host name or IP address`},
		{"esxi01.example.com.", `"esxi01.example.com." is not a valid host name or IP address`},
		{"a:b:c", `"a:b:c" must be host or host:port`},
		{"[2001:db8::1]:", `port "" must be a number from 1 to 65535`},
		{"[2001:db8::1]:0", `port "0" must be a number from 1 to 65535`},
		{"[192.0.2.1]", `"[192.0.2.1]": only an IPv6 address can be in brackets`},
		{"[esxi01]", `"[esxi01]": only an IPv6 address can be in brackets`},
		{"[2001:db8::1", `"[2001:db8::1" must be host or host:port`},
		{strings.Repeat("a", 64) + ".example.com", `"` + strings.Repeat("a", 64) + `.example.com" is not a valid host name or IP address`},
	}
	for _, tt := range tests {
		if got := checkHost(tt.in); got != tt.want {
			t.Errorf("checkHost(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCheckListenAddress(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{":9272", ""},
		{"0.0.0.0:9272", ""},
		{"192.0.2.1:9272", ""},
		{"[::]:9272", ""},
		{"[fe80::1%eth0]:9272", ""},
		{"localhost:9272", ""},
		{"9272", `"9272" must be host:port or :port`},
		{"localhost", `"localhost" must be host:port or :port`},
		{":0", `port "0" must be a number from 1 to 65535`},
		{":http", `port "http" must be a number from 1 to 65535`},
		{"bad host:9272", `"bad host" is not a valid host name or IP address`},
	}
	for _, tt := range tests {
		if got := checkListenAddress(tt.in); got != tt.want {
			t.Errorf("checkListenAddress(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCheckPushURL(t *testing.T) {
	const userinfo = "must not contain a user name or a password; use proxmox.push.username and proxmox.push.password_file"
	tests := []struct {
		in, want string
	}{
		{"https://monitoring.example.com:8427/api/v1/import/prometheus", ""},
		{"https://192.0.2.10/api/v1/import/prometheus?extra_label=a=b", ""},
		{"HTTPS://monitoring.example.com/", ""},
		{"https://[2001:db8::1]:8427/", ""},
		{"http://monitoring.example.com/", "must use https, not http"},
		{"monitoring.example.com/api", "must start with https://"},
		{"https://pve01:s3cret@monitoring.example.com/", userinfo},
		{"https://pve01@monitoring.example.com/", userinfo},
		{"https://pve01:s3cret@monitoring.example.com:x/", "is not a valid URL"},
		{"https:///api", "must have a host name"},
		{"https:monitoring.example.com", "must have a host name"},
		{"https://:8427/api", "must have a host name"},
		{"https://monitoring.example.com/#x", "must not have a fragment (#)"},
		{"https://monitoring.example.com/#", "must not have a fragment (#)"},
		{"https://monitoring.example.com:0/", `port "0" must be a number from 1 to 65535`},
		{"https://monitoring.example.com:x/", `is not a valid URL: invalid port ":x" after host`},
		{"https://monitoring example.com/", `is not a valid URL: invalid character " " in host name`},
	}
	for _, tt := range tests {
		got := checkPushURL(tt.in)
		if got != tt.want {
			t.Errorf("checkPushURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if strings.Contains(got, "s3cret") {
			t.Errorf("checkPushURL(%q) shows the password: %q", tt.in, got)
		}
	}
}

func TestCheckPath(t *testing.T) {
	tests := []struct {
		in   string
		file bool
		want string
	}{
		{"/etc/hypervisor-exporter/ca.pem", true, ""},
		{"${CREDENTIALS_DIRECTORY}/push-password", true, ""},
		{"${CREDENTIALS_DIRECTORY}/sub/push-password", true, ""},
		{"/run/x/${HOME}/a", true, ""},
		{"", true, "must not be empty"},
		{"push-password", true, `"push-password" must be an absolute path`},
		{"${CREDENTIALS_DIRECTORY}", true, "${CREDENTIALS_DIRECTORY} is allowed only at the start of the path"},
		{"${CREDENTIALS_DIRECTORY}/", true, "must name a file after ${CREDENTIALS_DIRECTORY}/"},
		{"${CREDENTIALS_DIRECTORY}/a/${CREDENTIALS_DIRECTORY}/b", true, "${CREDENTIALS_DIRECTORY} is allowed only at the start of the path"},
		{"/x/${CREDENTIALS_DIRECTORY}/a", true, "${CREDENTIALS_DIRECTORY} is allowed only at the start of the path"},
		{"$CREDENTIALS_DIRECTORY/a", true, `"$CREDENTIALS_DIRECTORY/a" must be an absolute path`},
		{"/usr/sbin/ssacli", false, ""},
		{"${CREDENTIALS_DIRECTORY}/ssacli", false, "${CREDENTIALS_DIRECTORY} is expanded only in *_file keys; use an absolute path"},
		{"ssacli", false, `"ssacli" must be an absolute path`},
	}
	for _, tt := range tests {
		if got := checkPath(tt.in, tt.file); got != tt.want {
			t.Errorf("checkPath(%q, %v) = %q, want %q", tt.in, tt.file, got, tt.want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	tests := map[string]string{"20s": "20s", "1m0s": "1m", "10m0s": "10m", "1h0m0s": "1h", "1m30s": "1m30s", "2h30m0s": "2h30m", "0s": "0s"}
	for in, want := range tests {
		d, err := time.ParseDuration(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%s) = %q, want %q", in, got, want)
		}
	}
}
