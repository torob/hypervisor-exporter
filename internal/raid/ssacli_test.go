// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// parts makes a part list from triples: component, name, state.
func parts(s ...string) []part {
	var out []part
	for i := 0; i+2 < len(s); i += 3 {
		out = append(out, part{component: s[i], name: s[i+1], state: s[i+2]})
	}
	return out
}

func checkParts(t *testing.T, got, want []part) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for i := range max(len(got), len(want)) {
		var g, w part
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("part %d: got %+v, want %+v", i, g, w)
		}
	}
}

func TestParseSSACLIFixtures(t *testing.T) {
	const (
		gen10 = "HPE Smart Array P408i-a SR Gen10 in Slot 0 (Embedded)"
		p440  = "Smart Array P440ar in Slot 0 (Embedded)"
		p840  = "Smart Array P840 in Slot 1"
	)
	tests := []struct {
		name           string
		status, config string
		want           []part
	}{
		{
			name:   "one controller",
			status: "testdata/ssacli-status-one.txt",
			config: "testdata/ssacli-config-one.txt",
			want: parts(
				compController, gen10, "OK",
				compCache, gen10+"/cache", "OK",
				compBattery, gen10+"/battery", "OK",
				compLogical, gen10+"/logicaldrive 1", "OK",
				compLogical, gen10+"/logicaldrive 2", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:1", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:2", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:3", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:4", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:5", "OK",
				compPhysical, gen10+"/physicaldrive 1I:3:6", "OK",
			),
		},
		{
			name:   "two controllers, degraded, failed battery, no battery",
			status: "testdata/ssacli-status-two.txt",
			config: "testdata/ssacli-config-two.txt",
			want: parts(
				compController, p440, "OK",
				compCache, p440+"/cache", "Permanently Disabled",
				compBattery, p440+"/battery", "Failed (Replace Batteries/Capacitors)",
				compLogical, p440+"/logicaldrive 1", "Interim Recovery Mode",
				compLogical, p440+"/logicaldrive 2", "Recovering",
				compPhysical, p440+"/physicaldrive 1I:1:1", "OK",
				compPhysical, p440+"/physicaldrive 1I:1:2", "Failed",
				compPhysical, p440+"/physicaldrive 1I:1:3", "OK",
				compPhysical, p440+"/physicaldrive 1I:1:4", "Rebuilding",
				compPhysical, p440+"/physicaldrive 2I:1:5", "OK",
				compPhysical, p440+"/physicaldrive 2I:1:6", "Predictive Failure",
				compPhysical, p440+"/physicaldrive 2I:1:7", "OK",
				compController, p840, "OK",
				compCache, p840+"/cache", "Temporarily Disabled",
				compLogical, p840+"/logicaldrive 1", "OK",
				compPhysical, p840+"/physicaldrive 1I:0:1", "OK",
				compPhysical, p840+"/physicaldrive 1I:0:2", "OK",
				compPhysical, p840+"/physicaldrive 1I:0:3", "OK",
				compPhysical, p840+"/physicaldrive 1I:0:4", "OK",
				compPhysical, p840+"/physicaldrive 1I:0:5", "OK",
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSSACLI(readFile(t, tt.status), readFile(t, tt.config))
			if err != nil {
				t.Fatal(err)
			}
			checkParts(t, got, tt.want)
		})
	}
}

func TestParseSSACLIOrder(t *testing.T) {
	status := `
Smart Array P420i in Slot 0 (Embedded)
   Battery/Capacitor Status: Recharging
   Foo Status: OK
   Cache Status: Permanently Disabled
   Cache Status Details: Cache disabled; low batteries.
   Controller Status: OK
	Bar Status: Failed

Smart Array P420i in Slot 0 (Embedded)
   Controller Status: Failed
`
	config := "\r\n" + `Smart HBA H240 in Slot 2   (sn: PDNNF0ARH0000C)

   HBA Drives

      physicaldrive 1I:1:1 (port 1I:box 1:bay 1, SATA HDD, 4 TB, OK)

Smart Array P420i in Slot 0 (Embedded)   (sn: PDKRH0ARH0000D)

   Array A (SAS, Unused Space: 0  MB)

      physicaldrive 1I:2:1 (port 1I:box 2:bay 1, SAS HDD, 300 GB, OK)
      logicaldrive 1 (279.4 GB, RAID 0, OK)

Smart Array P420i in Slot 0 (Embedded)   (sn: PDKRH0ARH0000E)

      logicaldrive 1 (279.4 GB, RAID 0, Failed)
`
	const (
		p420 = "Smart Array P420i in Slot 0 (Embedded)"
		h240 = "Smart HBA H240 in Slot 2"
	)
	want := parts(
		compController, p420, "OK",
		compCache, p420+"/cache", "Permanently Disabled",
		compBattery, p420+"/battery", "Recharging",
		compOther, p420+"/other", "OK",
		compOther, p420+"/other", "Failed",
		compLogical, p420+"/logicaldrive 1", "OK",
		compPhysical, p420+"/physicaldrive 1I:2:1", "OK",
		compController, p420, "Failed",
		compLogical, p420+"/logicaldrive 1", "Failed",
		compPhysical, h240+"/physicaldrive 1I:1:1", "OK",
	)
	got, err := parseSSACLI([]byte(status), []byte(config))
	if err != nil {
		t.Fatal(err)
	}
	checkParts(t, got, want)
}

func TestParseSSACLIErrors(t *testing.T) {
	const (
		okStatus = "Smart Array P440ar in Slot 0 (Embedded)\n   Controller Status: OK\n"
		okConfig = "Smart Array P440ar in Slot 0 (Embedded)   (sn: X)\n"
	)
	tests := []struct {
		name           string
		status, config string
		want           string
	}{
		{"empty status", "", okConfig, "ssacli status: no controller status"},
		{"status line before heading", "   Controller Status: OK\n" + okStatus, okConfig, "before a controller heading"},
		{"error text", "Error: No controllers detected.\n", okConfig, "no controller status"},
		{"empty config", okStatus, "\n\n", "ssacli config: no controller heading"},
		{"drive before heading", okStatus, "      logicaldrive 1 (1 GB, RAID 1, OK)\n" + okConfig, "before a controller heading"},
		{"short logical drive", okStatus, okConfig + "      logicaldrive 1 (558.88 GB, RAID 1)\n", "does not parse"},
		{"short physical drive", okStatus, okConfig + "      physicaldrive 1I:1:1 (port 1I:box 1:bay 1, SAS HDD, 600 GB)\n", "does not parse"},
		{"no parentheses", okStatus, okConfig + "      physicaldrive 1I:1:1 port 1I\n", "does not parse"},
		{"no closing parenthesis", okStatus, okConfig + "      logicaldrive 1 (1 GB, RAID 1, OK\n", "does not parse"},
		{"no id", okStatus, okConfig + "      physicaldrive  (a, b, c, d)\n", "does not parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseSSACLI([]byte(tt.status), []byte(tt.config))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSSAHeading(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Smart Array P440ar in Slot 0 (Embedded)", "Smart Array P440ar in Slot 0 (Embedded)"},
		{"Smart Array P440ar in Slot 0 (Embedded)   (sn: PDNLH0BRH0000A)", "Smart Array P440ar in Slot 0 (Embedded)"},
		{"Smart Array P840 in Slot 1 (sn: PDNNF0ARH0000B)  ", "Smart Array P840 in Slot 1"},
		{"Smart Array (sn: X) in Slot 1", "Smart Array (sn: X) in Slot 1"},
	}
	for _, tt := range tests {
		if got := ssaHeading(tt.in); got != tt.want {
			t.Errorf("ssaHeading(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
