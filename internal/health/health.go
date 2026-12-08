// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package health converts the state texts of the data sources to health
// values.
package health

import "strings"

// Value is a health value. It is the value of the health metrics.
type Value int

// The health values.
const (
	OK       Value = 0
	Warning  Value = 1
	Critical Value = 2
	Unknown  Value = 3
)

// State texts that the exporter makes for IPMI sensors.
const (
	StateNominal   = "nominal"
	StateWarning   = "warning"
	StateCritical  = "critical"
	StateNoReading = "no reading"
)

// ESXi converts an ESXi status key (green, yellow, red, gray or unknown, in
// any case) to a health value and the state text in lowercase.
func ESXi(key string) (Value, string) {
	state := strings.ToLower(strings.TrimSpace(key))
	switch state {
	case "green":
		return OK, state
	case "yellow":
		return Warning, state
	case "red":
		return Critical, state
	case "":
		return Unknown, "unknown"
	}
	return Unknown, state
}

var raid = map[string]Value{
	"OK": OK, "Optimal": OK, "Optl": OK, "Onln": OK, "Good": OK, "UGood": OK,
	"GHS": OK, "DHS": OK, "JBOD": OK, "Not Configured": OK,

	"Rebuilding": Warning, "Rbld": Warning, "Recovering": Warning, "Rec": Warning,
	"Predictive Failure": Warning, "Interim Recovery Mode": Warning,
	"Dgrd": Warning, "Pdgd": Warning, "Degraded": Warning,
	"Ready for Rebuild": Warning, "Cpybck": Warning,
	"Permanently Disabled": Warning, "Temporarily Disabled": Warning,

	"Failed": Critical, "OfLn": Critical, "Offln": Critical, "Offline": Critical,
	"Missing": Critical, "Msng": Critical, "UBad": Critical, "UBUnsp": Critical,
}

// RAID converts the exact state text of ssacli or storcli to a health value.
// If the full text is not known, RAID uses the text before " (": for example
// "Failed (Replace Batteries/Capacitors)" gives Critical. Other text gives
// Unknown.
func RAID(text string) Value {
	if v, ok := raid[text]; ok {
		return v
	}
	if head, _, found := strings.Cut(text, " ("); found {
		if v, ok := raid[head]; ok {
			return v
		}
	}
	return Unknown
}
