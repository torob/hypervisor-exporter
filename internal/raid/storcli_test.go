// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"strings"
	"testing"
)

func TestParseStorCLIFixtures(t *testing.T) {
	tests := []struct {
		file string
		want []part
	}{
		{
			file: "testdata/storcli-cachevault.json",
			want: parts(
				compController, "c0", "Optimal",
				compBattery, "c0/battery", "Optimal",
				compLogical, "c0/v0", "Optl",
				compLogical, "c0/v1", "Dgrd",
				compLogical, "c0/v2", "Rec",
				compPhysical, "c0/e252/s0", "Onln",
				compPhysical, "c0/e252/s1", "Onln",
				compPhysical, "c0/e252/s2", "Onln",
				compPhysical, "c0/e252/s3", "Rbld",
				compPhysical, "c0/e252/s4", "Onln",
				compPhysical, "c0/e252/s5", "UGood",
				compPhysical, "c0/e252/s6", "Onln",
				compPhysical, "c0/e252/s7", "Onln",
			),
		},
		{
			file: "testdata/storcli-bbu.json",
			want: parts(
				compController, "c0", "Needs Attention",
				compBattery, "c0/battery", "Optimal",
				compLogical, "c0/v0", "Optl",
				compLogical, "c0/v1", "Dgrd",
				compPhysical, "c0/e8/s0", "Onln",
				compPhysical, "c0/e8/s1", "Onln",
				compPhysical, "c0/e8/s2", "Onln",
				compPhysical, "c0/e8/s3", "Offln",
				compController, "c1", "Optimal",
				compPhysical, "c1/s0", "JBOD",
				compPhysical, "c1/s1", "UGood",
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got, err := parseStorCLI(readFile(t, tt.file))
			if err != nil {
				t.Fatal(err)
			}
			checkParts(t, got, tt.want)
		})
	}
}

// storcliDoc makes a storcli output with one controller.
func storcliDoc(commandStatus, responseData string) string {
	s := `{"Controllers":[{"Command Status":{` + commandStatus + `}`
	if responseData != "" {
		s += `,"Response Data":{` + responseData + `}`
	}
	return s + `}]}`
}

func TestParseStorCLIController(t *testing.T) {
	const status = `"Status":{"Controller Status":"Optimal"}`
	tests := []struct {
		name string
		in   string
		want string // The controller name.
	}{
		{"number", storcliDoc(`"Controller":3,"Status":"Success"`, status), "c3"},
		{"string", storcliDoc(`"Controller":"3","Status":"Success"`, status), "c3"},
		{"string with spaces", storcliDoc(`"Controller":" 03 ","Status":"Success"`, status), "c3"},
		{"from Basics", storcliDoc(`"Status":"Success"`, `"Basics":{"Controller":2},`+status), "c2"},
		{"null, from Basics", storcliDoc(`"Controller":null,"Status":"Success"`, `"Basics":{"Controller":"4"},`+status), "c4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStorCLI([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			checkParts(t, got, parts(compController, tt.want, "Optimal"))
		})
	}
}

func TestParseStorCLIErrors(t *testing.T) {
	const (
		ok     = `"Controller":0,"Status":"Success"`
		status = `"Status":{"Controller Status":"Optimal"}`
	)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", "storcli: unexpected end of JSON input"},
		{"garbage", "Segmentation fault\n", "storcli: invalid character"},
		{"truncated", `{"Controllers":[{"Command Status":{`, "storcli: unexpected end"},
		{"no controllers", `{}`, "no controller in the output"},
		{"empty controllers", `{"Controllers":[]}`, "no controller in the output"},
		{"command failure", storcliDoc(`"Controller":0,"Status":"Failure","Description":"Un-supported command"`, ""), `c0: command status "Failure": Un-supported command`},
		{"no response data", storcliDoc(ok, ""), "c0: no controller status"},
		{"no controller status", storcliDoc(ok, `"Status":{"BBU Status":0}`), "c0: no controller status"},
		{"no controller number", storcliDoc(`"Status":"Success"`, status), "no controller number"},
		{"bad controller number", storcliDoc(`"Controller":"x","Status":"Success"`, status), "controller number"},
		{"negative controller number", storcliDoc(`"Controller":-1,"Status":"Success"`, status), "controller number"},
		{"bad virtual drive", storcliDoc(ok, status+`,"VD LIST":[{"DG/VD":"0","State":"Optl"}]`), `virtual drive "0" does not parse`},
		{"bad physical drive", storcliDoc(ok, status+`,"PD LIST":[{"EID:Slt":"252","State":"Onln"}]`), `physical drive "252" does not parse`},
		{"physical drive without slot", storcliDoc(ok, status+`,"PD LIST":[{"EID:Slt":"252: ","State":"Onln"}]`), "does not parse"},
		{"wrong type", storcliDoc(ok, `"Status":{"Controller Status":1}`), "cannot unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseStorCLI([]byte(tt.in))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}
