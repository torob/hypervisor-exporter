// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ssaController holds the parts of one ssacli controller.
type ssaController struct {
	name     string // The heading without " (sn: ...)".
	status   []part // From "ctrl all show status".
	logical  []part // From "ctrl all show config".
	physical []part // From "ctrl all show config".
}

// parseSSACLI parses the output of "ssacli ctrl all show status" and "ssacli
// ctrl all show config". The order of the parts: for each controller of the
// status output, the controller, cache, battery and other status lines, then
// its logical drives and physical drives. A controller that is only in the
// config output comes last.
func parseSSACLI(statusOut, configOut []byte) ([]part, error) {
	status, err := parseSSAStatus(string(statusOut))
	if err != nil {
		return nil, fmt.Errorf("ssacli status: %w", err)
	}
	config, err := parseSSAConfig(string(configOut))
	if err != nil {
		return nil, fmt.Errorf("ssacli config: %w", err)
	}
	used := make([]bool, len(config))
	var parts []part
	for _, c := range status {
		// Match by name, in order. Two controllers with the same name match
		// in source order.
		for j := range config {
			if !used[j] && config[j].name == c.name {
				used[j] = true
				c.logical, c.physical = config[j].logical, config[j].physical
				break
			}
		}
		parts = c.appendParts(parts)
	}
	for j := range config {
		if !used[j] {
			parts = config[j].appendParts(parts)
		}
	}
	return parts, nil
}

// statusRank gives the order of the status parts of a controller.
var statusRank = map[string]int{compController: 0, compCache: 1, compBattery: 2, compOther: 3}

func (c *ssaController) appendParts(parts []part) []part {
	slices.SortStableFunc(c.status, func(a, b part) int {
		return statusRank[a.component] - statusRank[b.component]
	})
	parts = append(parts, c.status...)
	parts = append(parts, c.logical...)
	return append(parts, c.physical...)
}

// parseSSAStatus parses "ssacli ctrl all show status". A line that is not
// indented is a controller heading. Indented "<key> Status: <state>" lines
// give the parts; other lines are ignored.
func parseSSAStatus(out string) ([]ssaController, error) {
	var ctrls []ssaController
	found := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, " \t\r\n")
		if line == "" {
			continue
		}
		if !indented(line) {
			ctrls = append(ctrls, ssaController{name: ssaHeading(line)})
			continue
		}
		key, state, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.HasSuffix(key, "Status") {
			continue
		}
		if len(ctrls) == 0 {
			return nil, fmt.Errorf("line %.80q before a controller heading", line)
		}
		c := &ctrls[len(ctrls)-1]
		p := part{state: strings.TrimSpace(state)}
		switch key {
		case "Controller Status":
			p.component, p.name = compController, c.name
			found = true
		case "Cache Status":
			p.component, p.name = compCache, c.name+"/cache"
		case "Battery/Capacitor Status":
			p.component, p.name = compBattery, c.name+"/battery"
		default:
			p.component, p.name = compOther, c.name+"/other"
		}
		c.status = append(c.status, p)
	}
	if !found {
		return nil, errors.New("no controller status")
	}
	return ctrls, nil
}

// parseSSAConfig parses "ssacli ctrl all show config". A line that is not
// indented is a controller heading. Indented "logicaldrive" and
// "physicaldrive" lines give the drives; other lines are ignored.
func parseSSAConfig(out string) ([]ssaController, error) {
	var ctrls []ssaController
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, " \t\r\n")
		if line == "" {
			continue
		}
		if !indented(line) {
			ctrls = append(ctrls, ssaController{name: ssaHeading(line)})
			continue
		}
		t := strings.TrimSpace(line)
		var (
			kind, prefix string
			stateField   int // The state is this field in the parentheses.
		)
		switch {
		case strings.HasPrefix(t, "logicaldrive "):
			kind, prefix, stateField = compLogical, "logicaldrive ", 2
		case strings.HasPrefix(t, "physicaldrive "):
			kind, prefix, stateField = compPhysical, "physicaldrive ", 3
		default:
			continue
		}
		if len(ctrls) == 0 {
			return nil, fmt.Errorf("line %.80q before a controller heading", t)
		}
		id, fields, ok := ssaDrive(t[len(prefix):])
		if !ok || len(fields) <= stateField {
			return nil, fmt.Errorf("line %.80q does not parse", t)
		}
		c := &ctrls[len(ctrls)-1]
		p := part{component: kind, name: c.name + "/" + prefix + id, state: fields[stateField]}
		if kind == compLogical {
			c.logical = append(c.logical, p)
		} else {
			c.physical = append(c.physical, p)
		}
	}
	if len(ctrls) == 0 {
		return nil, errors.New("no controller heading")
	}
	return ctrls, nil
}

// ssaDrive splits "<id> (f1, f2, ...)" into the id and the fields.
func ssaDrive(s string) (string, []string, bool) {
	id, rest, ok := strings.Cut(s, " (")
	id = strings.TrimSpace(id)
	if !ok || id == "" || !strings.HasSuffix(rest, ")") {
		return "", nil, false
	}
	fields := strings.Split(rest[:len(rest)-1], ",")
	for i, f := range fields {
		fields[i] = strings.TrimSpace(f)
	}
	return id, fields, true
}

// ssaHeading returns the controller name from a heading: the line without a
// trailing " (sn: ...)".
func ssaHeading(line string) string {
	line = strings.TrimSpace(line)
	if i := strings.LastIndex(line, "(sn:"); i >= 0 && strings.HasSuffix(line, ")") {
		line = strings.TrimSpace(line[:i])
	}
	return line
}

func indented(line string) bool {
	return line[0] == ' ' || line[0] == '\t'
}
