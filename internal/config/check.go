// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

// The value checks. Each function returns an error text without the key
// path, or "" if the value is correct.

// checkPath checks that p is absolute. If cred is true, a path that starts
// with ${CREDENTIALS_DIRECTORY}/ counts as absolute.
func checkPath(p string, cred bool) string {
	const v = "${CREDENTIALS_DIRECTORY}"
	switch {
	case p == "":
		return "must not be empty"
	case cred && strings.HasPrefix(p, credPrefix):
		if p == credPrefix {
			return "must name a file after " + credPrefix
		}
		if strings.Contains(p[len(credPrefix):], v) {
			return v + " is allowed only at the start of the path"
		}
		return ""
	case strings.Contains(p, v):
		if cred {
			return v + " is allowed only at the start of the path"
		}
		return v + " is expanded only in *_file keys; use an absolute path"
	case !filepath.IsAbs(p):
		return fmt.Sprintf("%q must be an absolute path", p)
	}
	return ""
}

// checkPort checks a port number.
func checkPort(p string) string {
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Sprintf("port %q must be a number from 1 to 65535", p)
	}
	return ""
}

// validHostname reports whether h is a DNS name: labels of 1 to 63 letters,
// digits, "-" or "_", separated by dots.
func validHostname(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, c := range label {
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
			if !ok {
				return false
			}
		}
	}
	return true
}

func isIPv6(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() == nil && strings.Contains(s, ":")
}

// checkHost checks an esxi.hosts entry: host, host:port, an IPv6 address,
// [IPv6] or [IPv6]:port.
func checkHost(s string) string {
	const form = "must be host or host:port"
	switch {
	case s == "":
		return "must not be empty"
	case strings.Contains(s, "://"):
		return fmt.Sprintf("%q %s, without a scheme", s, form)
	case strings.Contains(s, "@"):
		return fmt.Sprintf("%q %s, without a user name", s, form)
	case strings.ContainsAny(s, "/?#"):
		return fmt.Sprintf("%q %s, without a path", s, form)
	case isIPv6(s):
		return ""
	case strings.HasPrefix(s, "["):
		host, port := s, ""
		if !strings.HasSuffix(s, "]") {
			var err error
			if host, port, err = net.SplitHostPort(s); err != nil {
				return fmt.Sprintf("%q %s", s, form)
			}
			host = "[" + host + "]"
		}
		if !isIPv6(host[1 : len(host)-1]) {
			return fmt.Sprintf("%q: only an IPv6 address can be in brackets", s)
		}
		if port != "" || strings.HasSuffix(s, ":") {
			return checkPort(port)
		}
		return ""
	case strings.Contains(s, ":"):
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			return fmt.Sprintf("%q %s", s, form)
		}
		if msg := checkPort(port); msg != "" {
			return msg
		}
		s = host
	}
	if net.ParseIP(s) == nil && !validHostname(s) {
		return fmt.Sprintf("%q is not a valid host name or IP address", s)
	}
	return ""
}

// checkListenAddress checks host:port or :port.
func checkListenAddress(s string) string {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Sprintf("%q must be host:port or :port", s)
	}
	if msg := checkPort(port); msg != "" {
		return msg
	}
	if host == "" || validHostname(host) {
		return ""
	}
	if _, err := netip.ParseAddr(host); err != nil {
		return fmt.Sprintf("%q is not a valid host name or IP address", host)
	}
	return ""
}

// checkPushURL checks push.url. The error text never contains the URL,
// because it can contain a password.
func checkPushURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		if strings.Contains(s, "@") {
			return "is not a valid URL"
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "is not a valid URL: " + err.Error()
	}
	switch {
	case u.User != nil:
		return "must not contain a user name or a password; use proxmox.push.username and proxmox.push.password_file"
	case u.Scheme != "https":
		if u.Scheme == "" {
			return "must start with https://"
		}
		return fmt.Sprintf("must use https, not %s", u.Scheme)
	case u.Host == "" || u.Hostname() == "":
		return "must have a host name"
	case u.Fragment != "" || strings.Contains(s, "#"):
		return "must not have a fragment (#)"
	}
	if p := u.Port(); p != "" {
		return checkPort(p)
	}
	return ""
}
