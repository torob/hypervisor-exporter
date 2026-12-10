// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// The YAML tags that the decoder compares.
const (
	strTag   = "!!str"
	intTag   = "!!int"
	nullTag  = "!!null"
	mergeTag = "!!merge"
)

// lineError is one configuration error.
type lineError struct {
	line int    // 0: not known.
	text string // Starts with the key path, if there is one.
}

func (e *lineError) Error() string {
	if e.line > 0 {
		return "line " + strconv.Itoa(e.line) + ": " + e.text
	}
	return e.text
}

var yamlLineRE = regexp.MustCompile(`^yaml: line ([0-9]+): (.*)$`)

// parseYAML parses data into a node tree. It returns nil for an empty file.
// The error is a YAML syntax error, or a second YAML document.
func parseYAML(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, syntaxError(err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, syntaxError(err)
	default:
		line := extra.Line
		if len(extra.Content) > 0 {
			line = extra.Content[0].Line
		}
		return nil, &lineError{line: line, text: "the file must have only one YAML document"}
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	return doc.Content[0], nil
}

// syntaxError changes a yaml parser error into a lineError.
func syntaxError(err error) error {
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	if m := yamlLineRE.FindStringSubmatch(msg); m != nil {
		line, _ := strconv.Atoi(m[1])
		return &lineError{line: line, text: "invalid YAML: " + m[2]}
	}
	return &lineError{text: "invalid YAML: " + strings.TrimPrefix(msg, "yaml: ")}
}

// field is one key of a mapping, or one item of a list.
type field struct {
	path string     // The full key path, for example esxi.listen.address.
	line int        // The line of the key. If the key is not set: the line of the parent key.
	val  *yaml.Node // The value with aliases resolved. nil: the key is not set.
}

func (f field) isSet() bool  { return f.val != nil }
func (f field) isNull() bool { return f.val != nil && f.val.ShortTag() == nullTag }

// mapping is a mapping node with its keys checked.
type mapping struct {
	field
	keys map[string]field
}

// get returns the key name of m. The result is a key that is not set if m is
// nil or does not have the key.
func (m *mapping) get(name string) field {
	if m == nil {
		return field{}
	}
	if f, ok := m.keys[name]; ok {
		return f
	}
	return field{path: join(m.path, name), line: m.line}
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// resolve follows an alias to its node.
func resolve(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode && i < 10; i++ {
		n = n.Alias
	}
	return n
}

// describe names the type of n for an error text.
func describe(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	}
	switch tag := n.ShortTag(); tag {
	case strTag:
		return "a string"
	case intTag:
		return "an integer"
	case "!!float":
		return "a number"
	case "!!bool":
		return "a boolean"
	case "!!timestamp":
		return "a timestamp"
	case nullTag:
		return "no value"
	default:
		return "a value with the tag " + tag
	}
}

// decoder walks the node tree and collects all errors.
type decoder struct {
	errs     []*lineError
	check    bool // The value checks are on: the current section is in the scope.
	hostname func() (string, error)
}

// oneLine keeps each error on one line, also with a newline in a key or a
// value.
var oneLine = strings.NewReplacer("\n", `\n`, "\r", `\r`)

func (d *decoder) add(f field, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if f.path != "" {
		text = f.path + ": " + text
	}
	d.errs = append(d.errs, &lineError{line: f.line, text: oneLine.Replace(text)})
}

// typeErr reports an unknown key, a type error or a value that does not
// parse. This is an error in every scope.
func (d *decoder) typeErr(f field, format string, args ...any) {
	d.add(f, format, args...)
}

// valueErr reports a missing key or a bad value. This is an error only if
// the section is in the scope.
func (d *decoder) valueErr(f field, format string, args ...any) {
	if d.check {
		d.add(f, format, args...)
	}
}

// mapping reads f as a mapping with the known keys. It reports unknown and
// duplicate keys. It returns nil if f is not set, has no value or is not a
// mapping. hint is added to the error for a section with no value.
func (d *decoder) mapping(f field, hint string, known ...string) *mapping {
	switch {
	case !f.isSet():
		return nil
	case f.isNull():
		d.valueErr(f, "has no value%s", hint)
		return nil
	case f.val.Kind != yaml.MappingNode:
		d.typeErr(f, "must be a mapping, not %s", describe(f.val))
		return nil
	}
	m := &mapping{field: f, keys: make(map[string]field, len(known))}
	c := f.val.Content
	for i := 0; i+1 < len(c); i += 2 {
		k := resolve(c[i])
		kf := field{path: join(f.path, k.Value), line: c[i].Line, val: resolve(c[i+1])}
		switch {
		case k.Kind != yaml.ScalarNode:
			d.typeErr(field{path: f.path, line: c[i].Line}, "a key must be a string, not %s", describe(k))
		case k.ShortTag() == mergeTag:
			d.typeErr(kf, "merge keys are not supported")
		case !slices.Contains(known, k.Value):
			d.typeErr(kf, "unknown key; the known keys are %s", strings.Join(known, ", "))
		default:
			if prev, dup := m.keys[k.Value]; dup {
				d.typeErr(kf, "key is already set at line %d", prev.line)
				continue
			}
			m.keys[k.Value] = kf
		}
	}
	return m
}

// scalar returns the scalar node of f, or false if f is not set, has no
// value, or is not a scalar.
func (d *decoder) scalar(f field, want string) (*yaml.Node, bool) {
	switch {
	case !f.isSet():
		return nil, false
	case f.isNull():
		d.valueErr(f, "has no value; set a value or remove the key")
		return nil, false
	case f.val.Kind != yaml.ScalarNode:
		d.typeErr(f, "must be %s, not %s", want, describe(f.val))
		return nil, false
	}
	return f.val, true
}

// str reads a string. Any scalar is a string, as written.
func (d *decoder) str(f field) (string, bool) {
	n, ok := d.scalar(f, "a string")
	if !ok {
		return "", false
	}
	return n.Value, true
}

func (d *decoder) integer(f field) (int, bool) {
	n, ok := d.scalar(f, "an integer")
	if !ok {
		return 0, false
	}
	if n.ShortTag() != intTag {
		d.typeErr(f, "must be an integer, not %s", describe(n))
		return 0, false
	}
	var v int
	if err := n.Decode(&v); err != nil {
		d.typeErr(f, "%q is not a valid integer", n.Value)
		return 0, false
	}
	return v, true
}

func (d *decoder) duration(f field) (time.Duration, bool) {
	n, ok := d.scalar(f, "a duration")
	if !ok {
		return 0, false
	}
	if n.ShortTag() != strTag {
		d.typeErr(f, "must be a duration with a unit, for example 30s, not %s", describe(n))
		return 0, false
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		d.typeErr(f, "%q is not a valid duration; use a number with a unit, for example 30s", n.Value)
		return 0, false
	}
	return v, true
}

// dur is a resolved duration key.
type dur struct {
	v    time.Duration
	path string // The key path, for error texts of other keys.
	text string // The value as written, or the default.
	ok   bool   // false: the value is bad; an error was reported.
}

// durationOr reads a duration with a default value.
func (d *decoder) durationOr(f field, def time.Duration) dur {
	if !f.isSet() {
		return dur{v: def, path: f.path, text: formatDuration(def), ok: true}
	}
	v, ok := d.duration(f)
	return dur{v: v, path: f.path, text: f.val.Value, ok: ok}
}

// atLeast reads a duration with a default value and a minimum.
func (d *decoder) atLeast(f field, def, minimum time.Duration) dur {
	v := d.durationOr(f, def)
	if v.ok && v.v < minimum {
		d.valueErr(f, "must be at least %s", formatDuration(minimum))
	}
	return v
}

// timeout reads the timeout of an interval. The default is the smaller of
// def and half of the interval. A timeout that is set must be more than 0
// and less than the interval.
func (d *decoder) timeout(f field, def time.Duration, interval dur) time.Duration {
	if !f.isSet() {
		return min(def, interval.v/2)
	}
	v, ok := d.duration(f)
	switch {
	case !ok:
	case v <= 0:
		d.valueErr(f, "must be more than 0s")
	case interval.ok && v >= interval.v:
		d.valueErr(f, "must be less than %s (%s)", interval.path, interval.text)
	}
	return v
}

// formatDuration writes v in the short form: 1m, not 1m0s.
func formatDuration(v time.Duration) string {
	s := v.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// required reads a string that must be set and not empty.
func (d *decoder) required(f field) string {
	if !f.isSet() {
		d.valueErr(f, "value is required")
		return ""
	}
	s, ok := d.str(f)
	if ok && s == "" {
		d.valueErr(f, "must not be empty")
	}
	return s
}

// username reads a required basic auth user name.
func (d *decoder) username(f field) string {
	s := d.required(f)
	if strings.Contains(s, ":") {
		d.valueErr(f, `must not contain ":"`)
	}
	return s
}

// file reads a *_file key. The path can start with ${CREDENTIALS_DIRECTORY}/.
func (d *decoder) file(f field, required bool) string {
	if !f.isSet() {
		if required {
			d.valueErr(f, "value is required")
		}
		return ""
	}
	p, ok := d.str(f)
	if ok {
		if msg := checkPath(p, true); msg != "" {
			d.valueErr(f, "%s", msg)
		}
	}
	return p
}

// program reads the path of a program. ${CREDENTIALS_DIRECTORY} is not
// expanded in this key.
func (d *decoder) program(f field, def string) string {
	if !f.isSet() {
		return def
	}
	p, ok := d.str(f)
	if ok {
		if msg := checkPath(p, false); msg != "" {
			d.valueErr(f, "%s", msg)
		}
	}
	return p
}

// list reads a list. It returns the items, or false if f is not set, has no
// value or is not a list.
func (d *decoder) list(f field) ([]field, bool) {
	switch {
	case !f.isSet():
		return nil, false
	case f.isNull():
		d.valueErr(f, "has no value; set a list or remove the key")
		return nil, false
	case f.val.Kind != yaml.SequenceNode:
		d.typeErr(f, "must be a list, not %s", describe(f.val))
		return nil, false
	}
	items := make([]field, len(f.val.Content))
	for i, n := range f.val.Content {
		items[i] = field{path: fmt.Sprintf("%s[%d]", f.path, i), line: n.Line, val: resolve(n)}
	}
	return items, true
}

// config reads the top level.
func (d *decoder) config(root *yaml.Node, scope Scope) *Config {
	var m *mapping
	switch {
	case root == nil || root.ShortTag() == nullTag:
		m = &mapping{}
	case root.Kind != yaml.MappingNode:
		d.typeErr(field{line: root.Line}, "the file must be a YAML mapping, not %s", describe(root))
		return nil
	default:
		m = d.mapping(field{val: root}, "", "sensor_roles", "esxi", "proxmox")
	}
	cfg := &Config{}
	d.check = true
	cfg.SensorRoles, cfg.Roles = d.sensorRoles(m.get("sensor_roles"))

	esxi, proxmox := m.get("esxi"), m.get("proxmox")
	switch scope {
	case ScopeValidate:
		if !esxi.isSet() && !proxmox.isSet() {
			d.add(field{}, "the file must have an esxi section, a proxmox section, or both")
		}
	case ScopeESXi:
		if !esxi.isSet() {
			d.add(esxi, "section is required")
		}
	case ScopeProxmox:
		if !proxmox.isSet() {
			d.add(proxmox, "section is required")
		}
	default:
		d.add(field{}, "unknown configuration scope %d", scope)
	}

	d.check = scope == ScopeValidate || scope == ScopeESXi
	if e := d.esxi(esxi); d.check {
		cfg.ESXi = e
	}
	d.check = scope == ScopeValidate || scope == ScopeProxmox
	if p := d.proxmox(proxmox); d.check {
		cfg.Proxmox = p
	}
	return cfg
}

// sensorRoles reads sensor_roles and compiles the rules with
// sensor.Compile. It reports each error of sensor.Compile at the line of the
// key.
func (d *decoder) sensorRoles(f field) ([]sensor.RuleSpec, *sensor.Roles) {
	items, _ := d.list(f)
	var specs []sensor.RuleSpec
	var rules []*mapping // The mapping of each spec.
	for _, item := range items {
		m := d.mapping(item, "", "match", "sensor_type", "role")
		if m == nil {
			continue
		}
		good := true
		read := func(name string) string {
			kf := m.get(name)
			if !kf.isSet() {
				return ""
			}
			s, ok := d.str(kf)
			good = good && ok
			return s
		}
		spec := sensor.RuleSpec{Match: read("match"), SensorType: read("sensor_type"), Role: read("role")}
		if !good {
			continue
		}
		specs = append(specs, spec)
		rules = append(rules, m)
	}
	roles, errs := sensor.Compile(specs)
	for _, err := range errs {
		var re *sensor.RuleError
		if errors.As(err, &re) && re.Index >= 0 && re.Index < len(rules) {
			d.valueErr(rules[re.Index].get(re.Key), "%v", re.Err)
		} else {
			d.valueErr(f, "%v", err)
		}
	}
	return specs, roles
}

func (d *decoder) esxi(f field) *ESXi {
	m := d.mapping(f, "", "listen", "hosts", "username", "password_file", "ca_file",
		"interval", "timeout", "concurrency", "login_backoff")
	if m == nil {
		return nil
	}
	e := &ESXi{
		Listen:       d.listen(m.get("listen")),
		Hosts:        d.hosts(m.get("hosts")),
		Username:     d.required(m.get("username")),
		PasswordFile: d.file(m.get("password_file"), true),
		CAFile:       d.file(m.get("ca_file"), true),
	}
	interval := d.atLeast(m.get("interval"), defaultESXiInterval, minESXiInterval)
	e.Interval = interval.v
	e.Timeout = d.timeout(m.get("timeout"), defaultESXiTimeout, interval)

	e.Concurrency = defaultConcurrency
	if cf := m.get("concurrency"); cf.isSet() {
		v, ok := d.integer(cf)
		if ok && (v < 1 || v > maxConcurrency) {
			d.valueErr(cf, "must be from 1 to %d", maxConcurrency)
		}
		e.Concurrency = v
	}
	e.LoginBackoff = d.atLeast(m.get("login_backoff"), defaultLoginBackoff, minLoginBackoff).v
	return e
}

func (d *decoder) listen(f field) Listen {
	l := Listen{Address: defaultListenAddress}
	m := d.mapping(f, "", "address", "tls_cert_file", "tls_key_file", "client_ca_file", "username", "password_file")
	if m == nil {
		if !f.isSet() {
			d.valueErr(f, "section is required")
		}
		return l
	}
	if af := m.get("address"); af.isSet() {
		if s, ok := d.str(af); ok {
			l.Address = s
			if msg := checkListenAddress(s); msg != "" {
				d.valueErr(af, "%s", msg)
			}
		}
	}
	// TLS is optional: set both TLS files, or neither for plain HTTP. A
	// client certificate needs TLS.
	cert, key, ca := m.get("tls_cert_file"), m.get("tls_key_file"), m.get("client_ca_file")
	l.TLSCertFile = d.file(cert, false)
	l.TLSKeyFile = d.file(key, false)
	l.ClientCAFile = d.file(ca, false)
	switch {
	case cert.isSet() && !key.isSet():
		d.valueErr(key, "value is required when %s is set", cert.path)
	case key.isSet() && !cert.isSet():
		d.valueErr(cert, "value is required when %s is set", key.path)
	case ca.isSet() && !cert.isSet():
		d.valueErr(ca, "is allowed only with %s and %s", cert.path, key.path)
	}
	l.Username = d.username(m.get("username"))
	l.PasswordFile = d.file(m.get("password_file"), true)
	return l
}

func (d *decoder) hosts(f field) []string {
	if !f.isSet() {
		d.valueErr(f, "value is required")
		return nil
	}
	items, ok := d.list(f)
	if !ok {
		return nil
	}
	if len(items) == 0 {
		d.valueErr(f, "must have at least one host")
	}
	hosts := make([]string, 0, len(items))
	seen := make(map[string]string, len(items))
	for _, item := range items {
		s, ok := d.str(item)
		if !ok {
			continue
		}
		hosts = append(hosts, s)
		if msg := checkHost(s); msg != "" {
			d.valueErr(item, "%s", msg)
			continue
		}
		if prev, dup := seen[s]; dup {
			d.valueErr(item, "%q is already in the list at %s", s, prev)
			continue
		}
		seen[s] = item.path
	}
	return hosts
}

func (d *decoder) proxmox(f field) *Proxmox {
	m := d.mapping(f, "", "node", "interval", "push", "ipmi", "storage")
	if m == nil {
		return nil
	}
	p := &Proxmox{Node: d.node(m.get("node"))}
	interval := d.atLeast(m.get("interval"), defaultProxmoxInterval, minProxmoxInterval)
	p.Interval = interval.v
	p.Push = d.push(m.get("push"), interval, p.Node)
	p.IPMI = d.ipmi(m.get("ipmi"))
	p.Storage = d.storage(m.get("storage"))
	return p
}

// node reads proxmox.node. The default is the short host name.
func (d *decoder) node(f field) string {
	if f.isSet() {
		s, ok := d.str(f)
		if ok && s == "" {
			d.valueErr(f, "must not be empty")
		}
		return s
	}
	if !d.check {
		return ""
	}
	h, err := d.hostname()
	if err != nil {
		d.valueErr(f, "is not set, and the host name is not available: %v", err)
		return ""
	}
	short, _, _ := strings.Cut(h, ".")
	if short == "" {
		d.valueErr(f, "is not set, and the short host name is empty")
	}
	return short
}

func (d *decoder) push(f field, interval dur, node string) Push {
	m := d.mapping(f, "", "url", "username", "password_file", "ca_file", "timeout", "max_buffer_age")
	if m == nil {
		if !f.isSet() {
			d.valueErr(f, "section is required")
		}
		return Push{}
	}
	p := Push{Username: node}
	uf := m.get("url")
	p.URL = d.required(uf)
	if p.URL != "" {
		if msg := checkPushURL(p.URL); msg != "" {
			d.valueErr(uf, "%s", msg)
		}
	}
	if m.get("username").isSet() {
		p.Username = d.username(m.get("username"))
	}
	p.PasswordFile = d.file(m.get("password_file"), true)
	p.CAFile = d.file(m.get("ca_file"), true)
	p.Timeout = d.timeout(m.get("timeout"), defaultPushTimeout, interval)
	af := m.get("max_buffer_age")
	age := d.durationOr(af, defaultMaxBufferAge)
	if age.ok && (age.v < 0 || age.v > maxMaxBufferAge) {
		d.valueErr(af, "must be from 0s to %s", formatDuration(maxMaxBufferAge))
	}
	p.MaxBufferAge = age.v
	return p
}

func (d *decoder) ipmi(f field) *IPMI {
	m := d.mapping(f, `; write "ipmi: {}" to use the default values, or remove the key`, "interval", "timeout")
	if m == nil {
		return nil
	}
	interval := d.atLeast(m.get("interval"), defaultIPMIInterval, minIPMIInterval)
	return &IPMI{
		Interval: interval.v,
		Timeout:  d.timeout(m.get("timeout"), defaultIPMITimeout, interval),
	}
}

func (d *decoder) storage(f field) *Storage {
	m := d.mapping(f, `; write "storage: {}" to use the default values, or remove the key`,
		"interval", "timeout", "ssacli_path", "storcli_path")
	if m == nil {
		return nil
	}
	interval := d.atLeast(m.get("interval"), defaultStorageInterval, minStorageInterval)
	return &Storage{
		Interval:    interval.v,
		Timeout:     d.timeout(m.get("timeout"), defaultStorageTimeout, interval),
		SSACLIPath:  d.program(m.get("ssacli_path"), defaultSSACLIPath),
		StorCLIPath: d.program(m.get("storcli_path"), defaultStorCLIPath),
	}
}
