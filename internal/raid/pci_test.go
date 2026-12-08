// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestScanPCI(t *testing.T) {
	tests := []struct {
		name string
		devs []fakeDev
		want pciScan
	}{
		{name: "empty"},
		{
			name: "HPE smartpqi with the SAS class",
			devs: []fakeDev{{addr: "0000:5c:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x1590"}},
			want: pciScan{hpe: true},
		},
		{
			name: "HP hpsa",
			devs: []fakeDev{{addr: "0000:03:00.0", class: "0x010400", driver: "hpsa", vendor: "0x103c"}},
			want: pciScan{hpe: true},
		},
		{
			name: "HPE vendor in upper case",
			devs: []fakeDev{{addr: "0000:03:00.0", class: "0x010400", driver: "hpsa", vendor: "0x103C"}},
			want: pciScan{hpe: true},
		},
		{
			name: "smartpqi and hpsa not from HPE",
			devs: []fakeDev{
				{addr: "0000:5c:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x9005"},
				{addr: "0000:5d:00.0", class: "0x010400", driver: "hpsa"},
				{addr: "0000:5e:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x15d9"},
			},
			want: pciScan{unsupported: []pciDevice{
				{addr: "0000:5c:00.0", driver: "smartpqi"},
				{addr: "0000:5d:00.0", driver: "hpsa"},
				{addr: "0000:5e:00.0", driver: "smartpqi"},
			}},
		},
		{
			name: "HPE and other smartpqi",
			devs: []fakeDev{
				{addr: "0000:5c:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x1590"},
				{addr: "0000:86:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x9005"},
			},
			want: pciScan{hpe: true, unsupported: []pciDevice{{addr: "0000:86:00.0", driver: "smartpqi"}}},
		},
		{
			name: "megaraid_sas",
			devs: []fakeDev{{addr: "0000:3b:00.0", class: "0x010400", driver: "megaraid_sas"}},
			want: pciScan{megaraid: true},
		},
		{
			name: "known driver without a class file",
			devs: []fakeDev{{addr: "0000:3b:00.0", driver: "megaraid_sas"}},
			want: pciScan{megaraid: true},
		},
		{
			name: "other drivers and classes",
			devs: []fakeDev{
				{addr: "0000:00:17.0", class: "0x010601", driver: "ahci"},
				{addr: "0000:18:00.0", class: "0x020000", driver: "ixgbe"},
				{addr: "0000:af:00.0", class: "0x010802", driver: "nvme"},
				{addr: "0000:b0:00.0", class: "0x010700", driver: "mpt3sas"},
				{addr: "0000:b1:00.0", driver: "pcieport"},
			},
		},
		{
			name: "Intel VMD with the RAID class",
			devs: []fakeDev{{addr: "0000:64:05.5", class: "0x010400", driver: "vmd"}},
		},
		{
			name: "ahci in RAID mode",
			devs: []fakeDev{
				{addr: "0000:00:17.0", class: "0x010400", driver: "ahci"},
				{addr: "0000:00:0e.0", class: "0x010400", driver: "vmd"},
			},
			want: pciScan{unsupported: []pciDevice{{addr: "0000:00:17.0", driver: "ahci"}}},
		},
		{
			name: "unsupported RAID class, in address order",
			devs: []fakeDev{
				{addr: "0000:d8:00.0", class: "0x010400"},
				{addr: "0000:5e:00.0", class: "0x010400", driver: "aacraid"},
				{addr: "0000:3b:00.0", class: "0x010400", driver: "megaraid_sas"},
			},
			want: pciScan{megaraid: true, unsupported: []pciDevice{
				{addr: "0000:5e:00.0", driver: "aacraid"},
				{addr: "0000:d8:00.0"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := fakePCI(t, tt.devs...)
			got, err := scanPCI(filepath.Join(root, "sys/bus/pci/devices"))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestScanPCINoDirectory(t *testing.T) {
	if _, err := scanPCI(filepath.Join(t.TempDir(), "sys/bus/pci/devices")); err == nil {
		t.Fatal("no error for a missing directory")
	}
}
