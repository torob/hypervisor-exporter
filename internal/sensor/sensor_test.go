// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package sensor

import (
	"errors"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
)

func TestParseType(t *testing.T) {
	for _, typ := range []Type{Temperature, Fan, Voltage, Current, Power, Other} {
		got, ok := ParseType(string(typ))
		if !ok || got != typ {
			t.Errorf("ParseType(%q) = %q, %v", typ, got, ok)
		}
	}
	for _, s := range []string{"", "Temperature", "temp", "fans", " fan", "unknown"} {
		if got, ok := ParseType(s); ok || got != "" {
			t.Errorf("ParseType(%q) = %q, %v, want \"\", false", s, got, ok)
		}
	}
}

func TestUnits(t *testing.T) {
	for _, u := range []Unit{Celsius, RPM, Percent, Volts, Amperes, Watts, UnitNone} {
		if u == "" || string(u) != strings.ToLower(string(u)) {
			t.Errorf("unit %q is empty or not lowercase", u)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	cases := []struct {
		name string
		spec RuleSpec
		keys []string // The RuleError.Key of each error.
		want []string // The text of each error.
	}{
		{"no match", RuleSpec{Role: "inlet"}, []string{"match"}, []string{"sensor_roles[1]: match: value is required"}},
		{"bad match", RuleSpec{Match: "CPU(", Role: "cpu"}, []string{"match"}, []string{"sensor_roles[1]: match: error parsing regexp: missing closing ): `CPU(`"}},
		{"match breaks the anchors", RuleSpec{Match: "a)|(b", Role: "x"}, []string{"match"}, []string{"sensor_roles[1]: match: error parsing regexp: unexpected ): `a)|(b`"}},
		{"bad type", RuleSpec{Match: "x", SensorType: "Fan", Role: "x"}, []string{"sensor_type"}, []string{`sensor_roles[1]: sensor_type: "Fan" is not one of temperature, fan, voltage, current, power, other`}},
		{"no role", RuleSpec{Match: "x"}, []string{"role"}, []string{"sensor_roles[1]: role: value is required"}},
		{"bad role", RuleSpec{Match: "x", Role: "Inlet-1"}, []string{"role"}, []string{`sensor_roles[1]: role: "Inlet-1" must use only lowercase letters, digits and _`}},
		{"all bad", RuleSpec{Match: "(", SensorType: "x"}, []string{"match", "sensor_type", "role"}, []string{
			"sensor_roles[1]: match: error parsing regexp: missing closing ): `(`",
			`sensor_roles[1]: sensor_type: "x" is not one of temperature, fan, voltage, current, power, other`,
			"sensor_roles[1]: role: value is required",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			good := RuleSpec{Match: "Inlet Temp", Role: "inlet"}
			r, errs := Compile([]RuleSpec{good, c.spec, good})
			var got, keys []string
			for _, err := range errs {
				got = append(got, err.Error())
				var re *RuleError
				if !errors.As(err, &re) {
					t.Fatalf("error %q is a %T, want a *RuleError", err, err)
				}
				if re.Index != 1 {
					t.Errorf("error %q: Index = %d, want 1", err, re.Index)
				}
				keys = append(keys, re.Key)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got errors\n%q\nwant\n%q", got, c.want)
			}
			if !slices.Equal(keys, c.keys) {
				t.Errorf("got keys %q, want %q", keys, c.keys)
			}
			// The good rules still work.
			if r == nil || len(r.rules) != 2 {
				t.Fatalf("got %v, want 2 rules", r)
			}
		})
	}
}

// The regexp error stays available with errors.As.
func TestRuleErrorUnwrap(t *testing.T) {
	_, errs := Compile([]RuleSpec{{Match: "(", Role: "x"}})
	if len(errs) != 1 {
		t.Fatalf("got %d errors, want 1", len(errs))
	}
	var se *syntax.Error
	if !errors.As(errs[0], &se) || se.Code != syntax.ErrMissingParen {
		t.Errorf("errors.As(%v, *syntax.Error) = %v", errs[0], se)
	}
}

func TestCompileEmpty(t *testing.T) {
	r, errs := Compile(nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := r.Role("x", Fan); got != "" {
		t.Errorf("got role %q, want none", got)
	}
}

func TestRole(t *testing.T) {
	r, errs := Compile([]RuleSpec{
		{Match: "CPU", SensorType: "temperature", Role: "cpu"},
		{Match: "Inlet Temp|Ambient", Role: "inlet"},
		{Match: "PS Status( #[0-9]+)?", Role: "psu"},
		{Match: "Fan.*", SensorType: "fan", Role: "fan"},
		{Match: "Fan 1", Role: "never"}, // The rule before wins.
		{Match: ".*Temp", SensorType: "temperature", Role: "other_temp"},
		{Match: "(?i)exhaust", Role: "exhaust"},
	})
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	cases := []struct {
		name string
		typ  Type
		want string
	}{
		{"CPU", Temperature, "cpu"},
		{"CPU", Fan, ""},                         // Type filter.
		{"CPU1 Temp", Temperature, "other_temp"}, // Anchored: CPU does not match CPU1 Temp.
		{"CPU1 Temp", Voltage, ""},
		{"My CPU", Temperature, ""},
		{"Inlet Temp", Power, "inlet"}, // No type filter.
		{"Inlet Temp", Temperature, "inlet"},
		{"Ambient", Other, "inlet"},
		{"Ambient Temp", Temperature, "other_temp"},
		{"Inlet Temp 2", Temperature, ""}, // Anchored at the end.
		{"PS Status", Other, "psu"},
		{"PS Status #2", Other, "psu"},
		{"PS Status #x", Other, ""},
		{"Fan 1", Fan, "fan"},     // First rule wins.
		{"Fan 1", Other, "never"}, // The fan rule does not match the type.
		{"EXHAUST", Temperature, "exhaust"},
		{"", Temperature, ""},
	}
	for _, c := range cases {
		if got := r.Role(c.name, c.typ); got != c.want {
			t.Errorf("Role(%q, %s) = %q, want %q", c.name, c.typ, got, c.want)
		}
	}
}

func TestRoleNil(t *testing.T) {
	var r *Roles
	if got := r.Role("CPU", Temperature); got != "" {
		t.Errorf("nil Roles: got %q, want none", got)
	}
}

func TestUnique(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"no repeats", []string{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"repeats", []string{"PS Status", "PS Status", "Fan", "PS Status"}, []string{"PS Status", "PS Status #2", "Fan", "PS Status #3"}},
		{"source name with suffix first", []string{"x #2", "x", "x"}, []string{"x #2", "x", "x #3"}},
		{"source name with suffix later", []string{"x", "x", "x #2"}, []string{"x", "x #2", "x #2 #2"}},
		{"source name with suffix between", []string{"x", "x #2", "x", "x"}, []string{"x", "x #2", "x #3", "x #4"}},
		{"suffix gap", []string{"x #3", "x", "x", "x"}, []string{"x #3", "x", "x #2", "x #4"}},
		{"empty names", []string{"", ""}, []string{"", " #2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var n Names
			var got []string
			for _, s := range c.in {
				got = append(got, n.Unique(s))
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
			seen := map[string]bool{}
			for _, s := range got {
				if seen[s] {
					t.Errorf("name %q is not unique", s)
				}
				seen[s] = true
			}
		})
	}
}

// FuzzUnique checks that Unique always returns unique names, and the name
// itself the first time.
func FuzzUnique(f *testing.F) {
	f.Add("a\x00a\x00a #2\x00a")
	f.Fuzz(func(t *testing.T, list string) {
		var n Names
		seen := map[string]bool{}
		first := map[string]bool{}
		for _, s := range strings.Split(list, "\x00") {
			got := n.Unique(s)
			if seen[got] {
				t.Fatalf("name %q is not unique", got)
			}
			seen[got] = true
			if !first[s] && !seen[s] {
				t.Fatalf("first %q became %q", s, got)
			}
			first[s] = true
		}
	})
}
