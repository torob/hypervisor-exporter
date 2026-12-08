// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// raidClass is the start of the PCI class of a RAID controller (mass
// storage, RAID bus). HPE Smart Array controllers with smartpqi have the SAS
// class 0x0107, so the driver test comes first. Intel VMD devices also have
// this class, but they are NVMe domain controllers, not RAID controllers.
const raidClass = "0x0104"

// pciDevice is a RAID controller that the reader does not support: another
// driver, or smartpqi or hpsa on a card that is not from HPE.
type pciDevice struct {
	addr   string // PCI address, for example 0000:5e:00.0.
	driver string // Empty if no driver is bound.
}

// pciScan is the result of scanPCI.
type pciScan struct {
	hpe         bool        // An HPE controller has the driver smartpqi or hpsa.
	megaraid    bool        // A controller has the driver megaraid_sas.
	unsupported []pciDevice // In PCI address order.
}

// scanPCI reads the PCI devices in dir (/sys/bus/pci/devices). A device that
// disappears during the scan is skipped.
func scanPCI(dir string) (pciScan, error) {
	var res pciScan
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res, fmt.Errorf("read pci devices: %w", err)
	}
	for _, e := range entries {
		addr := e.Name()
		driver, err := pciDriver(filepath.Join(dir, addr, "driver"))
		if err != nil {
			return res, err
		}
		switch driver {
		case "smartpqi", "hpsa":
			// Microchip/Adaptec cards also use these drivers, but ssacli
			// supports only HPE cards.
			if hpeVendor(filepath.Join(dir, addr, "subsystem_vendor")) {
				res.hpe = true
			} else {
				res.unsupported = append(res.unsupported, pciDevice{addr: addr, driver: driver})
			}
			continue
		case "megaraid_sas":
			res.megaraid = true
			continue
		case "vmd":
			// Intel VMD: the NVMe drives behind it are normal NVMe devices.
			// There is no RAID state to read, so the device gets no series.
			continue
		}
		class, err := os.ReadFile(filepath.Join(dir, addr, "class"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return res, fmt.Errorf("read pci class: %w", err)
		}
		if strings.HasPrefix(strings.TrimSpace(string(class)), raidClass) {
			res.unsupported = append(res.unsupported, pciDevice{addr: addr, driver: driver})
		}
	}
	return res, nil
}

// hpeVendor reports whether the PCI subsystem vendor in file is HPE (0x103c
// Hewlett-Packard or 0x1590 Hewlett Packard Enterprise). A file that cannot be
// read gives false.
func hpeVendor(file string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(string(b))) {
	case "0x103c", "0x1590":
		return true
	}
	return false
}

// pciDriver returns the name of the driver of a PCI device: the base name of
// the target of its driver link, or "" if the device has no driver.
func pciDriver(link string) (string, error) {
	target, err := os.Readlink(link)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read pci driver: %w", err)
	}
	return filepath.Base(target), nil
}
