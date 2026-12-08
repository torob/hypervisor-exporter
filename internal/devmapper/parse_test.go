// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package devmapper

import (
	"fmt"
	"testing"
)

// Lines in the format of "dmsetup table" and "dmsetup status" (Linux 6.x),
// with the final space.
const (
	lvmTable = "0 204800 thin-pool 253:2 253:3 128 0 1 skip_block_zeroing "
	pveTable = "0 3770646528 thin-pool 253:2 253:3 128 1048576 0 "
)

var parseTests = []struct {
	name          string
	table, status string
	want          ThinPool
}{
	{
		name:   "rw",
		table:  lvmTable,
		status: "0 204800 thin-pool 1 19/1024 64/1600 - rw discard_passdown queue_if_no_space - 1024 ",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 64, DataTotal: 1600, MetaUsed: 19, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "rw large pool",
		table:  pveTable,
		status: "0 3770646528 thin-pool 47 32148/4145152 1063427/29458176 - rw discard_passdown queue_if_no_space - 1024 ",
		want: ThinPool{
			DataBlockSectors: 128, DataUsed: 1063427, DataTotal: 29458176,
			MetaUsed: 32148, MetaTotal: 4145152, Mode: "rw",
		},
	},
	{
		name:   "end of line",
		table:  lvmTable + "\n",
		status: "0 204800 thin-pool 1 19/1024 64/1600 - rw discard_passdown queue_if_no_space - 1024 \n",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 64, DataTotal: 1600, MetaUsed: 19, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "no final space",
		table:  "0 204800 thin-pool 253:2 253:3 1024 0 0",
		status: "0 204800 thin-pool 1 19/1024 64/200 - rw discard_passdown queue_if_no_space - 1024",
		want:   ThinPool{DataBlockSectors: 1024, DataUsed: 64, DataTotal: 200, MetaUsed: 19, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "ro and needs_check",
		table:  lvmTable,
		status: "0 204800 thin-pool 5 211/1024 812/1600 - ro discard_passdown queue_if_no_space needs_check 1024 ",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 812, DataTotal: 1600, MetaUsed: 211, MetaTotal: 1024, Mode: "ro"},
	},
	{
		name:   "out_of_data_space",
		table:  lvmTable,
		status: "0 204800 thin-pool 9 230/1024 1600/1600 - out_of_data_space discard_passdown error_if_no_space - 1024 ",
		want: ThinPool{
			DataBlockSectors: 128, DataUsed: 1600, DataTotal: 1600,
			MetaUsed: 230, MetaTotal: 1024, Mode: "out_of_data_space",
		},
	},
	{
		name:   "held metadata root",
		table:  lvmTable,
		status: "0 204800 thin-pool 3 40/1024 100/1600 1037 rw no_discard_passdown queue_if_no_space - 1024 ",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 100, DataTotal: 1600, MetaUsed: 40, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "old kernel without needs_check and threshold",
		table:  "0 204800 thin-pool 253:2 253:3 128 0 0 ",
		status: "0 204800 thin-pool 1 19/1024 64/1600 - rw discard_passdown queue_if_no_space ",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 64, DataTotal: 1600, MetaUsed: 19, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "tabs",
		table:  "0\t204800\tthin-pool\t253:2\t253:3\t128\t0\t0",
		status: "0\t204800\tthin-pool\t1\t19/1024\t64/1600\t-\trw",
		want:   ThinPool{DataBlockSectors: 128, DataUsed: 64, DataTotal: 1600, MetaUsed: 19, MetaTotal: 1024, Mode: "rw"},
	},
	{
		name:   "maximum numbers",
		table:  "0 204800 thin-pool 253:2 253:3 18446744073709551615 0 0 ",
		status: "0 204800 thin-pool 18446744073709551615 18446744073709551615/18446744073709551615 0/18446744073709551615 - rw ",
		want: ThinPool{
			DataBlockSectors: 1<<64 - 1, DataUsed: 0, DataTotal: 1<<64 - 1,
			MetaUsed: 1<<64 - 1, MetaTotal: 1<<64 - 1, Mode: "rw",
		},
	},

	// Status that does not parse: mode fail, no error.
	{name: "Fail", table: lvmTable, status: "0 204800 thin-pool Fail", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "Fail with space", table: lvmTable, status: "0 204800 thin-pool Fail \n", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "Error", table: lvmTable, status: "0 204800 thin-pool Error", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "no status parameters", table: lvmTable, status: "0 204800 thin-pool", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "empty status", table: lvmTable, status: "", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "status without type", table: lvmTable, status: "0 204800", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "status with device name", table: lvmTable, status: "vg-pool-tpool: 0 204800 thin-pool 1 19/1024 64/1600 - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "status of two targets", table: lvmTable, status: "0 1 thin-pool 1 19/1024 64/1600 - rw\n1 1 thin-pool 1 19/1024 64/1600 - rw", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "unknown mode", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 64/1600 - out_of_metadata_space ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "no mode", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 64/1600 - ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "bad transaction id", table: lvmTable, status: "0 204800 thin-pool x 19/1024 64/1600 - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "bad metadata", table: lvmTable, status: "0 204800 thin-pool 1 19-1024 64/1600 - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "bad data used", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 -1/1600 - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "bad data total", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 64/ - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "data overflow", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 64/18446744073709551616 - rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "bad held root", table: lvmTable, status: "0 204800 thin-pool 1 19/1024 64/1600 x rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "fields in wrong order", table: lvmTable, status: "0 204800 thin-pool 1 64/1600 - 19/1024 rw ", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},

	// Table that does not parse or is not a thin pool: mode fail, no error.
	{name: "empty table", table: "", status: "0 204800 thin-pool Fail", want: ThinPool{Mode: "fail"}},
	{name: "table with device name", table: "vg-pool-tpool: " + lvmTable, status: "0 204800 thin-pool Fail", want: ThinPool{Mode: "fail"}},
	{name: "table of two targets", table: lvmTable + "\n" + lvmTable, status: "0 204800 thin-pool Fail", want: ThinPool{Mode: "fail"}},
	{name: "table without type", table: "0 204800", status: "0 204800 thin-pool Fail", want: ThinPool{Mode: "fail"}},
	{name: "table bad start", table: "x 204800 thin-pool 253:2 253:3 128 0 0", status: "0 204800 thin-pool Fail", want: ThinPool{Mode: "fail"}},
	{name: "linear table", table: "0 204800 linear 253:2 0", status: "0 204800 linear ", want: ThinPool{Mode: "fail"}},
	{name: "linear table, thin-pool status", table: "0 204800 linear 253:2 0", status: "0 204800 thin-pool 1 19/1024 64/1600 - rw ", want: ThinPool{Mode: "fail"}},
	{name: "thin status", table: lvmTable, status: "0 204800 thin 1024 204799", want: ThinPool{DataBlockSectors: 128, Mode: "fail"}},
	{name: "no data block size", table: "0 204800 thin-pool 253:2 253:3", status: "0 204800 thin-pool 1 19/1024 64/1600 - rw ", want: ThinPool{Mode: "fail"}},
	{name: "zero data block size", table: "0 204800 thin-pool 253:2 253:3 0 0 0", status: "0 204800 thin-pool 1 19/1024 64/1600 - rw ", want: ThinPool{Mode: "fail"}},
	{name: "bad data block size", table: "0 204800 thin-pool 253:2 253:3 64k 0 0", status: "0 204800 thin-pool 1 19/1024 64/1600 - rw ", want: ThinPool{Mode: "fail"}},
}

func TestParse(t *testing.T) {
	for _, tt := range parseTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseLines(tt.table, tt.status); got != tt.want {
				t.Errorf("parseLines() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestThinPoolSameAsParse checks that the ioctl path gives the same result as
// parseLines for each parseLines test whose lines have one target of one type.
func TestThinPoolSameAsParse(t *testing.T) {
	for _, tt := range parseTests {
		tType, tParams, ok1 := splitLine(tt.table)
		sType, sParams, ok2 := splitLine(tt.status)
		if !ok1 || !ok2 || tType != sType {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			k := &fakeKernel{devices: map[string][]fakeTarget{
				"vg-pool-tpool": {{typ: tType, table: tParams, status: sParams}},
			}}
			got, err := (&Control{sys: k}).ThinPool("vg-pool-tpool")
			if want := parseLines(tt.table, tt.status); err != nil || got != want {
				t.Errorf("ThinPool() = %+v, %v; parseLines() = %+v", got, err, want)
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	for _, tt := range parseTests {
		f.Add(tt.table, tt.status)
	}
	f.Fuzz(func(t *testing.T, table, status string) {
		p := parseLines(table, status)
		switch p.Mode {
		case "rw", "ro", "out_of_data_space":
			if p.DataBlockSectors == 0 {
				t.Errorf("parseLines() = %+v: DataBlockSectors is 0", p)
			}
		case "fail":
			if p.DataUsed != 0 || p.DataTotal != 0 || p.MetaUsed != 0 || p.MetaTotal != 0 {
				t.Errorf("parseLines() = %+v: mode fail with block counts", p)
			}
		default:
			t.Errorf("parseLines() = %+v: unknown mode", p)
		}
	})
}

func ExampleParse() {
	p := parseLines(
		"0 204800 thin-pool 253:2 253:3 128 0 1 skip_block_zeroing ",
		"0 204800 thin-pool 1 19/1024 64/1600 - rw discard_passdown queue_if_no_space - 1024 ",
	)
	fmt.Println("mode:", p.Mode)
	fmt.Println("data bytes:", p.DataUsed*p.DataBlockSectors*512, "of", p.DataTotal*p.DataBlockSectors*512)
	fmt.Println("metadata bytes:", p.MetaUsed*4096, "of", p.MetaTotal*4096)
	// Output:
	// mode: rw
	// data bytes: 4194304 of 104857600
	// metadata bytes: 77824 of 4194304
}
