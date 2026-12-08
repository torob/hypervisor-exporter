// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package sensor holds the sensor types and units, the sensor_roles rules,
// and the rule that makes names unique.
package sensor

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
)

// Type is the value of the sensor_type label.
type Type string

// The sensor types.
const (
	Temperature Type = "temperature"
	Fan         Type = "fan"
	Voltage     Type = "voltage"
	Current     Type = "current"
	Power       Type = "power"
	Other       Type = "other"
)

// ParseType returns the type with the name s.
func ParseType(s string) (Type, bool) {
	switch t := Type(s); t {
	case Temperature, Fan, Voltage, Current, Power, Other:
		return t, true
	}
	return "", false
}

// Unit is the value of the unit label.
type Unit string

// The sensor units.
const (
	Celsius  Unit = "celsius"
	RPM      Unit = "rpm"
	Percent  Unit = "percent"
	Volts    Unit = "volts"
	Amperes  Unit = "amperes"
	Watts    Unit = "watts"
	UnitNone Unit = "other"
)

// RuleSpec is one sensor_roles rule as written in the configuration.
type RuleSpec struct {
	Match      string
	SensorType string // Empty: all types.
	Role       string
}

type rule struct {
	re   *regexp.Regexp
	typ  Type
	role string
}

// Roles gives the role label of a sensor. A nil *Roles gives no roles.
type Roles struct {
	rules []rule
}

var roleRE = regexp.MustCompile(`^[a-z0-9_]+$`)

// RuleError is one problem in a sensor_roles rule.
type RuleError struct {
	Index int    // The index of the rule in the specs given to Compile.
	Key   string // The key with the problem: "match", "sensor_type" or "role".
	Err   error  // The problem, without the index and the key.
}

// Error returns "sensor_roles[<index>]: <key>: <problem>".
func (e *RuleError) Error() string {
	return "sensor_roles[" + strconv.Itoa(e.Index) + "]: " + e.Key + ": " + e.Err.Error()
}

// Unwrap returns e.Err.
func (e *RuleError) Unwrap() error { return e.Err }

// Compile checks and compiles the rules. It returns one error for each
// problem. Each error is a *RuleError. The rules with no problem are
// compiled also if other rules have problems.
func Compile(specs []RuleSpec) (*Roles, []error) {
	r := &Roles{}
	var errs []error
	for i, s := range specs {
		ok := true
		bad := func(key string, err error) {
			errs = append(errs, &RuleError{Index: i, Key: key, Err: err})
			ok = false
		}
		var re *regexp.Regexp
		if s.Match == "" {
			bad("match", errors.New("value is required"))
		} else {
			var err error
			if re, err = anchored(s.Match); err != nil {
				bad("match", err)
			}
		}
		var typ Type
		if s.SensorType != "" {
			var found bool
			if typ, found = ParseType(s.SensorType); !found {
				bad("sensor_type", fmt.Errorf("%q is not one of temperature, fan, voltage, current, power, other", s.SensorType))
			}
		}
		switch {
		case s.Role == "":
			bad("role", errors.New("value is required"))
		case !roleRE.MatchString(s.Role):
			bad("role", fmt.Errorf("%q must use only lowercase letters, digits and _", s.Role))
		}
		if ok {
			r.rules = append(r.rules, rule{re: re, typ: typ, role: s.Role})
		}
	}
	return r, errs
}

// anchored compiles ^(?:pattern)$. It checks the pattern alone first: a
// pattern such as "a)|(b" is valid in the anchored form, but not anchored.
func anchored(pattern string) (*regexp.Regexp, error) {
	if _, err := syntax.Parse(pattern, syntax.Perl); err != nil {
		return nil, err
	}
	return regexp.Compile(`^(?:` + pattern + `)$`)
}

// Role returns the role of the sensor with the given name and type, or "" if
// no rule matches. The first rule that matches gives the role. The name must
// be the value of the sensor label, with the " #2" suffix if it has one.
func (r *Roles) Role(name string, t Type) string {
	if r == nil {
		return ""
	}
	for _, x := range r.rules {
		if x.typ != "" && x.typ != t {
			continue
		}
		if x.re.MatchString(name) {
			return x.role
		}
	}
	return ""
}

// Names makes names unique in one read: the second "x" becomes "x #2", the
// third "x #3". The zero value is ready to use. Use a new Names for each read
// and for each label (sensor, name).
type Names struct {
	seen map[string]int
}

// Unique returns name, or name with a " #<n>" suffix if the name was already
// used.
func (n *Names) Unique(name string) string {
	if n.seen == nil {
		n.seen = make(map[string]int)
	}
	c := n.seen[name]
	n.seen[name] = c + 1
	if c == 0 {
		return name
	}
	for k := c + 1; ; k++ {
		cand := name + " #" + strconv.Itoa(k)
		if _, used := n.seen[cand]; !used {
			n.seen[cand] = 1
			return cand
		}
	}
}
