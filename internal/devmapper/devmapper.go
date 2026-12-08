// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package devmapper reads the state of LVM thin pools from the Linux device
// mapper, with the same data as "dmsetup table" and "dmsetup status".
package devmapper

import (
	"errors"
	"strings"
)

// ThinPool is the state of one thin-pool device.
type ThinPool struct {
	// DataBlockSectors is the size of one data block in 512-byte sectors,
	// from the table line.
	DataBlockSectors uint64
	// DataUsed and DataTotal are data blocks, from the status line.
	DataUsed, DataTotal uint64
	// MetaUsed and MetaTotal are metadata blocks of 4096 bytes, from the
	// status line.
	MetaUsed, MetaTotal uint64
	// Mode is "rw", "ro", "out_of_data_space" or "fail".
	Mode string
}

// ErrNoDevice means that the device does not exist.
var ErrNoDevice = errors.New("devmapper: no such device")

// Name returns the device-mapper name of the logical volume lv in the volume
// group vg: each "-" in the names is doubled, and a "-" joins them. Example:
// Name("pve", "vm-105-disk-0") = "pve-vm--105--disk--0". The device of the
// thin pool "data" is Name("pve", "data") + "-tpool".
func Name(vg, lv string) string {
	return strings.ReplaceAll(vg, "-", "--") + "-" + strings.ReplaceAll(lv, "-", "--")
}

// Source reads thin pools. *Control is the real source.
type Source interface {
	// ThinPool returns the state of the thin-pool device with the given
	// device-mapper name, for example "pve-data-tpool". It returns an error
	// that wraps ErrNoDevice if the device does not exist. A device that is
	// not a good thin pool gives Mode "fail" and no error; another error
	// means that the device-mapper access failed for all devices.
	ThinPool(name string) (ThinPool, error)
}
